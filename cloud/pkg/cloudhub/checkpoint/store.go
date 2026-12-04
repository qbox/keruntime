package checkpoint

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	"github.com/kubeedge/kubeedge/cloud/pkg/synccontroller"
	syncapi "github.com/kubeedge/kubeedge/pkg/apis/reliablesyncs/v1alpha1"
)

const (
	maxInflight       = 8
	requestsPerSecond = 50
	burst             = 10
	cacheCapacity     = 4096
	requestTimeout    = 2 * time.Second
	positiveTTL       = time.Second
	negativeTTL       = 250 * time.Millisecond
	maxConflicts      = 3
)

type Key struct {
	// An empty namespace identifies a ClusterObjectSync.
	Namespace string
	Name      string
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
}

type cacheItem struct {
	key     Key
	value   Record
	expires time.Time
}

// Store is shared by all sessions on one replica. It needs no List or Watch.
type Store struct {
	root    context.Context
	client  dynamic.Interface
	gate    chan struct{}
	limit   *rate.Limiter
	flights singleflight.Group

	mu         sync.Mutex
	generation uint64
	order      *list.List
	entries    map[Key]*list.Element
	ttl        time.Duration
	missingTTL time.Duration
	capacity   int
}

func New(ctx context.Context, client dynamic.Interface) *Store {
	return &Store{
		root: ctx, client: client, gate: make(chan struct{}, maxInflight), limit: rate.NewLimiter(requestsPerSecond, burst),
		order: list.New(), entries: make(map[Key]*list.Element), ttl: positiveTTL, missingTTL: negativeTTL, capacity: cacheCapacity,
	}
}

func (s *Store) resource(k Key) dynamic.ResourceInterface {
	gvr := syncapi.SchemeGroupVersion.WithResource("objectsyncs")
	if k.Namespace == "" {
		return s.client.Resource(syncapi.SchemeGroupVersion.WithResource("clusterobjectsyncs"))
	}
	return s.client.Resource(gvr).Namespace(k.Namespace)
}

func (s *Store) api(ctx context.Context, op string, fn func(context.Context) error) (err error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	defer func() {
		outcome := "ok"
		switch {
		case err == nil:
		case apierrors.IsNotFound(err):
			outcome = "not_found"
		case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
			outcome = "conflict"
		case apierrors.IsTooManyRequests(err):
			outcome = "throttled"
		case errors.Is(err, context.DeadlineExceeded):
			outcome = "timeout"
		default:
			outcome = "error"
		}
		monitor.ObjectSyncPointRequests.WithLabelValues(op, outcome).Inc()
	}()
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err = s.limit.Wait(ctx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return fn(ctx)
}

func (s *Store) cached(k Key) (Record, bool, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[k]; e != nil {
		v := e.Value.(cacheItem)
		if time.Now().Before(v.expires) {
			s.order.MoveToFront(e)
			return v.value, true, s.generation
		}
		s.removeCache(e)
	}
	return Record{}, false, s.generation
}

func (s *Store) removeCache(e *list.Element) {
	delete(s.entries, e.Value.(cacheItem).key)
	s.order.Remove(e)
}

func (s *Store) remember(k Key, v Record, epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Don't publish a late GET across a successful or ambiguous mutation.
	if s.generation != epoch {
		return
	}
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
	s.generation++
	if e := s.entries[k]; e != nil {
		s.removeCache(e)
	}
	s.mu.Unlock()
	s.flights.Forget(k.Namespace + "/" + k.Name)
}

func readRecord(o *unstructured.Unstructured) (Record, error) {
	rv, _, err := unstructured.NestedString(o.Object, "status", "objectResourceVersion")
	if err != nil {
		return Record{}, err
	}
	if o.GetUID() == "" || o.GetResourceVersion() == "" {
		return Record{}, fmt.Errorf("checkpoint response omitted identity or resourceVersion")
	}
	return Record{UID: o.GetUID(), ResourceVersion: o.GetResourceVersion(), Confirmed: rv}, nil
}

func (s *Store) get(ctx context.Context, k Key) (o *unstructured.Unstructured, err error) {
	err = s.api(ctx, "get", func(c context.Context) error {
		var e error
		o, e = s.resource(k).Get(c, k.Name, metav1.GetOptions{})
		return e
	})
	return
}

// Lookup coalesces point reads. A canceled session need not wait for a shared
// lookup that another session may still need.
func (s *Store) Lookup(ctx context.Context, k Key) (Record, error) {
	if v, ok, _ := s.cached(k); ok {
		return v, nil
	}
	ch := s.flights.DoChan(k.Namespace+"/"+k.Name, func() (interface{}, error) {
		v, ok, epoch := s.cached(k)
		if ok {
			return v, nil
		}
		o, err := s.get(s.root, k)
		if apierrors.IsNotFound(err) {
			s.remember(k, Record{}, epoch)
			return Record{}, nil
		}
		if err != nil {
			return nil, err
		}
		v, err = readRecord(o)
		if err == nil {
			s.remember(k, v, epoch)
		}
		return v, err
	})
	select {
	case <-ctx.Done():
		return Record{}, ctx.Err()
	case x := <-ch:
		if x.Err != nil {
			return Record{}, x.Err
		}
		return x.Val.(Record), nil
	}
}

// Prepare durably creates an unconfirmed checkpoint before first delivery.
// A missing observation is never inferred from an API error.
func (s *Store) Prepare(ctx context.Context, ref Reference) (Record, error) {
	for i := 0; i < maxConflicts; i++ {
		v, err := s.Lookup(ctx, ref.Key)
		if err != nil || v.UID != "" {
			return v, err
		}
		k := ref.Key
		kind := "ObjectSync"
		if k.Namespace == "" {
			kind = "ClusterObjectSync"
		}
		o := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": syncapi.SchemeGroupVersion.String(), "kind": kind,
			"spec": map[string]interface{}{"objectAPIVersion": ref.APIVersion, "objectKind": ref.Kind, "objectName": ref.ObjectName},
		}}
		o.SetName(k.Name)
		o.SetNamespace(k.Namespace)
		var created *unstructured.Unstructured
		err = s.api(ctx, "create", func(c context.Context) error {
			var e error
			created, e = s.resource(k).Create(c, o, metav1.CreateOptions{})
			return e
		})
		s.invalidate(k)
		if apierrors.IsAlreadyExists(err) {
			continue
		}
		if err != nil {
			return Record{}, err
		}
		v, err = readRecord(created)
		if err != nil {
			return Record{}, err
		}
		// Preserve compatibility with legacy reconciliation, where "0" means
		// pending. The status write is fenced by the freshly created version.
		if err = s.Acknowledge(ctx, k, v.UID, "0"); err != nil {
			return Record{}, err
		}
		v, err = s.Lookup(ctx, k)
		if err != nil || v.UID != "" {
			return v, err
		}
	}
	return Record{}, fmt.Errorf("checkpoint create conflicted")
}

// Acknowledge advances only the checkpoint incarnation that was prepared for
// this send. In particular an ACK can never recreate a removed checkpoint.
func (s *Store) Acknowledge(ctx context.Context, k Key, id types.UID, rv string) error {
	for i := 0; i < maxConflicts; i++ {
		o, err := s.get(ctx, k)
		if apierrors.IsNotFound(err) {
			s.invalidate(k)
			return nil
		}
		if err != nil {
			return err
		}
		v, err := readRecord(o)
		if err != nil {
			return err
		}
		if v.UID != id || (v.Confirmed != "" && synccontroller.CompareResourceVersion(v.Confirmed, rv) >= 0) {
			return nil
		}
		if err = unstructured.SetNestedField(o.Object, rv, "status", "objectResourceVersion"); err != nil {
			return err
		}
		err = s.api(ctx, "update_status", func(c context.Context) error {
			_, e := s.resource(k).UpdateStatus(c, o, metav1.UpdateOptions{})
			return e
		})
		s.invalidate(k)
		if apierrors.IsConflict(err) {
			continue
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return fmt.Errorf("checkpoint status update conflicted")
}

// Remove completes cleanup only for the exact checkpoint observed before the
// delete was sent. A subsequent write wins over delayed cleanup.
func (s *Store) Remove(ctx context.Context, k Key, v Record) error {
	if v.UID == "" {
		return nil
	}
	err := s.api(ctx, "delete", func(c context.Context) error {
		return s.resource(k).Delete(c, k.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &v.UID, ResourceVersion: &v.ResourceVersion}})
	})
	s.invalidate(k)
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}
