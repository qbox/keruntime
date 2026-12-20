package checkpoint

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	syncapi "github.com/kubeedge/kubeedge/pkg/apis/reliablesyncs/v1alpha1"
)

const (
	maxInflight       = 8
	requestsPerSecond = 50
	burst             = 10
	cacheCapacity     = 4096
	requestTimeout    = 2 * time.Second
	admissionTimeout  = 2 * time.Second
	maxPendingLookups = 1024
	positiveTTL       = time.Second
	negativeTTL       = 250 * time.Millisecond
	maxConflicts      = 3
)

type Key struct {
	// An empty namespace identifies a ClusterObjectSync.
	Namespace string
	Name      string
}

const onDemandNamePrefix = "od-"

// Name separates node and object identities without relying on UID format.
func Name(node, uid string) string {
	input := fmt.Sprintf("%d:%s%s", len(node), node, uid)
	digest := sha256.Sum256([]byte(input))
	return onDemandNamePrefix + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))
}

// IsOnDemandName keeps the disjoint, dot-free key format out of legacy
// reconciliation. Legacy keys always separate the node and UID with a dot.
func IsOnDemandName(name string) bool {
	if !strings.HasPrefix(name, onDemandNamePrefix) {
		return false
	}
	encoded := strings.TrimPrefix(name, onDemandNamePrefix)
	if len(encoded) != base32.StdEncoding.WithPadding(base32.NoPadding).EncodedLen(sha256.Size) {
		return false
	}
	for _, char := range encoded {
		if !(char >= 'a' && char <= 'z' || char >= '2' && char <= '7') {
			return false
		}
	}
	return true
}

type Reference struct {
	Key
	APIVersion, Kind, ObjectName string
}

// Record identifies the checkpoint incarnation used by one downstream send.
// An empty or zero Confirmed version is not an ACK.
type Record struct {
	UID             types.UID
	ResourceVersion string
	Confirmed       string
	object          *unstructured.Unstructured // immutable snapshot carrying the CAS version
}

type cacheItem struct {
	key     Key
	value   Record
	expires time.Time
}

var (
	errAdmission     = errors.New("checkpoint request could not enter API budget")
	errInvalidRecord = errors.New("invalid checkpoint")
)

// ParseVersion validates a resource version without risking a process panic.
func ParseVersion(rv string) (uint64, error) {
	return strconv.ParseUint(rv, 10, 64)
}

// Permanent reports request errors that should not consume a retry budget.
// NotFound for the specific checkpoint is handled before this classification.
func Permanent(err error) bool {
	return errors.Is(err, errInvalidRecord) || apierrors.IsForbidden(err) ||
		apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		apierrors.IsMethodNotSupported(err) || apierrors.IsUnsupportedMediaType(err)
}

// AdmissionLimited distinguishes local capacity from failed HTTP operations.
func AdmissionLimited(err error) bool { return errors.Is(err, errAdmission) }

func missingCheckpoint(err error, k Key) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Name == k.Name
}

type lookup struct {
	done        chan struct{}
	record      Record
	err         error
	invalidated bool
}

// Store is shared by all sessions on one replica. It needs no List or Watch.
type Store struct {
	root                 context.Context
	client               dynamic.Interface
	gate                 chan struct{}
	limit                *rate.Limiter
	admission            time.Duration
	request              time.Duration
	namespace            string
	additionalNamespaces map[string]bool
	deferredDeletes      deferredDeleteQueue

	mu            sync.Mutex
	lookups       map[Key]*lookup
	activeLookups int
	order         *list.List
	entries       map[Key]*list.Element
	ttl           time.Duration
	missingTTL    time.Duration
	capacity      int
}

func New(ctx context.Context, client dynamic.Interface, namespaces ...string) *Store {
	namespace := ""
	if len(namespaces) != 0 {
		namespace = namespaces[0]
	}
	var additional map[string]bool
	if len(namespaces) > 1 && namespace != "" {
		additional = make(map[string]bool, len(namespaces)-1)
		for _, ns := range namespaces[1:] {
			if ns != "" {
				additional[ns] = true
			}
		}
	}
	return &Store{
		additionalNamespaces: additional,
		namespace:            namespace,
		deferredDeletes:      deferredDeleteQueue{jobs: make(chan deferredDelete, deferredDeleteCapacity)},
		root:                 ctx, client: client, gate: make(chan struct{}, maxInflight), limit: rate.NewLimiter(requestsPerSecond, burst),
		admission: admissionTimeout, request: requestTimeout,
		order: list.New(), entries: make(map[Key]*list.Element), lookups: make(map[Key]*lookup),
		ttl: positiveTTL, missingTTL: negativeTTL, capacity: cacheCapacity,
	}
}

// AllowsAdditionalNamespace reports explicit extra delivery scopes only.
// An unscoped store must never widen a dispatcher's configured scope.
func (s *Store) AllowsAdditionalNamespace(ns string) bool {
	return s.additionalNamespaces[ns]
}

// Allows restricts namespaced checkpoints. Cluster-scoped checkpoints retain
// their existing cluster scope.
func (s *Store) Allows(k Key) bool {
	return k.Namespace == "" || s.namespace == "" || k.Namespace == s.namespace || s.AllowsAdditionalNamespace(k.Namespace)
}

func (s *Store) resource(k Key) dynamic.ResourceInterface {
	gvr := syncapi.SchemeGroupVersion.WithResource("objectsyncs")
	if k.Namespace == "" {
		return s.client.Resource(syncapi.SchemeGroupVersion.WithResource("clusterobjectsyncs"))
	}
	return s.client.Resource(gvr).Namespace(k.Namespace)
}

func (s *Store) api(ctx context.Context, op string, fn func(context.Context) error) (err error) {
	defer func() {
		outcome := "ok"
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			monitor.ObjectSyncAPIPermissionDegraded.WithLabelValues(op).Set(1)
		} else if err == nil {
			monitor.ObjectSyncAPIPermissionDegraded.WithLabelValues(op).Set(0)
		}
		switch {
		case err == nil:
		case errors.Is(err, errAdmission):
			outcome = "queue_timeout"
		case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
			outcome = "permission_denied"
		case apierrors.IsNotFound(err):
			outcome = "not_found"
		case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
			outcome = "conflict"
		case apierrors.IsTooManyRequests(err):
			outcome = "throttled"
		case errors.Is(err, context.DeadlineExceeded) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err):
			outcome = "timeout"
		default:
			outcome = "error"
		}
		monitor.ObjectSyncPointRequests.WithLabelValues(op, outcome).Inc()
	}()
	a, cancelAdmission := context.WithTimeout(ctx, s.admission)
	defer cancelAdmission()
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-a.Done():
		return fmt.Errorf("%w: %v", errAdmission, a.Err())
	}
	if err = s.limit.Wait(a); err != nil {
		return fmt.Errorf("%w: %v", errAdmission, err)
	}
	if err = a.Err(); err != nil {
		return fmt.Errorf("%w: %v", errAdmission, err)
	}
	cancelAdmission()

	// Waiting on a replica-wide slot/token does not spend the HTTP timeout.
	req, cancelRequest := context.WithTimeout(ctx, s.request)
	defer cancelRequest()
	return fn(req)
}

func (s *Store) cachedLocked(k Key) (Record, bool) {
	if e := s.entries[k]; e != nil {
		v := e.Value.(cacheItem)
		if time.Now().Before(v.expires) {
			s.order.MoveToFront(e)
			return v.value, true
		}
		s.removeCache(e)
	}
	return Record{}, false
}

func (s *Store) removeCache(e *list.Element) {
	delete(s.entries, e.Value.(cacheItem).key)
	s.order.Remove(e)
}

func (s *Store) rememberLocked(k Key, v Record) {
	if e := s.entries[k]; e != nil {
		s.removeCache(e)
	}
	ttl := s.ttl
	if v.UID == "" {
		ttl = s.missingTTL
	}
	s.entries[k] = s.order.PushFront(cacheItem{k, v, time.Now().Add(ttl)})
	if s.order.Len() > s.capacity {
		s.removeCache(s.order.Back())
	}
}

func (s *Store) invalidate(k Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[k]; e != nil {
		s.removeCache(e)
	}
	// A lookup invalidated for this key must not publish its old response.
	// No per-key version entry has to be retained after it completes.
	delete(s.lookups, k)
}

func readRecord(o *unstructured.Unstructured) (Record, error) {
	if o == nil {
		return Record{}, fmt.Errorf("%w: empty checkpoint response", errInvalidRecord)
	}
	rv, _, err := unstructured.NestedString(o.Object, "status", "objectResourceVersion")
	if err != nil {
		return Record{}, fmt.Errorf("%w: %v", errInvalidRecord, err)
	}
	if rv != "" {
		if _, err := ParseVersion(rv); err != nil {
			return Record{}, fmt.Errorf("%w: nonnumeric confirmed version", errInvalidRecord)
		}
	}
	if o.GetUID() == "" || o.GetResourceVersion() == "" {
		return Record{}, fmt.Errorf("%w: response omitted identity or resourceVersion", errInvalidRecord)
	}
	return Record{UID: o.GetUID(), ResourceVersion: o.GetResourceVersion(), Confirmed: rv, object: o}, nil
}

func (s *Store) get(ctx context.Context, k Key) (o *unstructured.Unstructured, err error) {
	err = s.api(ctx, "get", func(c context.Context) error {
		var e error
		o, e = s.resource(k).Get(c, k.Name, metav1.GetOptions{})
		return e
	})
	return
}

// Lookup coalesces point reads. Cancellation does not cancel another waiter,
// but invalidation makes waiters retry rather than consume a stale result.
func (s *Store) Lookup(ctx context.Context, k Key) (Record, error) {
	if !s.Allows(k) {
		return Record{}, fmt.Errorf("%w: checkpoint namespace outside canary scope", errInvalidRecord)
	}
	for ctx.Err() == nil {
		s.mu.Lock()
		if v, ok := s.cachedLocked(k); ok {
			s.mu.Unlock()
			return v, nil
		}
		f := s.lookups[k]
		if f == nil {
			if s.activeLookups >= maxPendingLookups {
				s.mu.Unlock()
				monitor.ObjectSyncPointRequests.WithLabelValues("get", "lookup_capacity").Inc()
				return Record{}, errAdmission
			}
			f = &lookup{done: make(chan struct{})}
			s.lookups[k] = f
			s.activeLookups++
			go s.readLookup(k, f)
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return Record{}, ctx.Err()
		case <-f.done:
			if !f.invalidated {
				return f.record, f.err
			}
		}
	}
	return Record{}, ctx.Err()
}

func (s *Store) readLookup(k Key, f *lookup) {
	o, err := s.get(s.root, k)
	var v Record
	switch {
	case missingCheckpoint(err, k):
		err = nil
	case err == nil:
		v, err = readRecord(o)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeLookups--
	if s.lookups[k] == f {
		delete(s.lookups, k)
		if err == nil {
			s.rememberLocked(k, v)
		}
	} else {
		f.invalidated = true
	}
	f.record, f.err = v, err
	close(f.done)
}

// Prepare durably initializes a checkpoint before tracked delivery. A missing
// observation is never inferred from an API or collection-level error.
func (s *Store) Prepare(ctx context.Context, ref Reference) (Record, error) {
	k := ref.Key
	for i := 0; i < maxConflicts; i++ {
		v, err := s.Lookup(ctx, k)
		if err != nil || (v.UID != "" && v.Confirmed != "") {
			return v, err
		}

		var o *unstructured.Unstructured
		if v.UID == "" {
			kind := "ObjectSync"
			if k.Namespace == "" {
				kind = "ClusterObjectSync"
			}
			pending := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": syncapi.SchemeGroupVersion.String(), "kind": kind,
				"spec": map[string]interface{}{"objectAPIVersion": ref.APIVersion, "objectKind": ref.Kind, "objectName": ref.ObjectName},
			}}
			pending.SetName(k.Name)
			pending.SetNamespace(k.Namespace)
			err = s.api(ctx, "create", func(c context.Context) error {
				var e error
				o, e = s.resource(k).Create(c, pending, metav1.CreateOptions{})
				return e
			})
			s.invalidate(k)
			if apierrors.IsAlreadyExists(err) {
				continue
			}
		} else {
			// A previous attempt may have created the record but failed to set
			// status. Read the full, current incarnation before updating it.
			o, err = s.get(ctx, k)
			if missingCheckpoint(err, k) {
				s.invalidate(k)
				continue
			}
		}
		if err != nil {
			return Record{}, err
		}
		v, err = readRecord(o)
		if err != nil || v.Confirmed != "" {
			return v, err
		}
		// Use the Create/GET response's UID and metadata.resourceVersion for
		// the optimistic status update. No extra GET is needed on success.
		v, err = s.updateStatus(ctx, k, o, "0")
		if apierrors.IsConflict(err) || missingCheckpoint(err, k) {
			continue
		}
		return v, err
	}
	return Record{}, fmt.Errorf("checkpoint initialization conflicted")
}

func (s *Store) updateStatus(ctx context.Context, k Key, o *unstructured.Unstructured, rv string) (Record, error) {
	o = o.DeepCopy() // Prepared and cached objects may be shared with other sessions.
	if err := unstructured.SetNestedField(o.Object, rv, "status", "objectResourceVersion"); err != nil {
		return Record{}, fmt.Errorf("%w: %v", errInvalidRecord, err)
	}
	var updated *unstructured.Unstructured
	err := s.api(ctx, "update_status", func(c context.Context) error {
		var e error
		updated, e = s.resource(k).UpdateStatus(c, o, metav1.UpdateOptions{})
		return e
	})
	if err != nil {
		s.invalidate(k)
		return Record{}, err
	}
	record, err := readRecord(updated)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lookups, k)
	if err == nil {
		// Reject an older successful response that arrived after a later
		// ACK for the same incarnation.
		old, cached := s.cachedLocked(k)
		oldVersion, _ := ParseVersion(old.Confirmed)
		currentVersion, _ := ParseVersion(record.Confirmed)
		if !cached || old.UID != record.UID || oldVersion <= currentVersion {
			s.rememberLocked(k, record)
		}
	} else if e := s.entries[k]; e != nil {
		s.removeCache(e)
	}
	return record, err
}

// Acknowledge advances only the checkpoint incarnation that was prepared for
// this send. In particular an ACK can never recreate a removed checkpoint.
func (s *Store) Acknowledge(ctx context.Context, k Key, id types.UID, rv string) error {
	return s.AcknowledgePrepared(ctx, k, Record{UID: id}, rv)
}

// AcknowledgePrepared tries the prepared CAS version first and reads only
// when it wasn't available or when another writer changed the record.
func (s *Store) AcknowledgePrepared(ctx context.Context, k Key, prepared Record, rv string) error {
	if !s.Allows(k) {
		return fmt.Errorf("%w: checkpoint namespace outside canary scope", errInvalidRecord)
	}
	version, err := ParseVersion(rv)
	if err != nil {
		return fmt.Errorf("%w: nonnumeric ACK version", errInvalidRecord)
	}
	record := prepared
	for i := 0; i < maxConflicts; i++ {
		if record.object == nil {
			o, err := s.get(ctx, k)
			if missingCheckpoint(err, k) {
				s.invalidate(k)
				return nil
			}
			if err != nil {
				return err
			}
			record, err = readRecord(o)
			if err != nil {
				return err
			}
		}
		confirmed, _ := ParseVersion(record.Confirmed)
		if record.UID != prepared.UID || (record.Confirmed != "" && confirmed >= version) {
			return nil
		}
		_, err = s.updateStatus(ctx, k, record.object, rv)
		if apierrors.IsConflict(err) {
			record = Record{}
			continue
		}
		if missingCheckpoint(err, k) {
			return nil
		}
		return err
	}
	return fmt.Errorf("checkpoint status update conflicted")
}

// Remove completes cleanup for the checkpoint incarnation observed before the
// delete was sent. A replacement checkpoint always wins over delayed cleanup.
func (s *Store) Remove(ctx context.Context, k Key, v Record) error {
	if !s.Allows(k) {
		return fmt.Errorf("%w: checkpoint namespace outside canary scope", errInvalidRecord)
	}
	if v.UID == "" {
		return nil
	}
	for i := 0; i < maxConflicts; i++ {
		err := s.deleteCheckpoint(ctx, k, v.UID, v.ResourceVersion)
		if missingCheckpoint(err, k) {
			return nil
		}
		if !apierrors.IsConflict(err) {
			return err
		}
		o, err := s.get(ctx, k)
		if missingCheckpoint(err, k) {
			return nil
		}
		if err != nil {
			return err
		}
		current, err := readRecord(o)
		if err != nil {
			return err
		}
		if current.UID != v.UID {
			return nil // A replacement is not the delete's checkpoint.
		}
		// A status update can advance the metadata version without changing
		// the checkpoint identity. Retry DELETE with fresh preconditions.
		v = current
	}
	return fmt.Errorf("checkpoint delete conflicted")
}

// deleteCheckpoint performs one UID- and resourceVersion-fenced point delete.
func (s *Store) deleteCheckpoint(ctx context.Context, k Key, uid types.UID, rv string) error {
	err := s.api(ctx, "delete", func(c context.Context) error {
		return s.resource(k).Delete(c, k.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	})
	s.invalidate(k)
	return err
}
