package certsync

import (
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	commonconstants "github.com/kubeedge/kubeedge/common/constants"
)

// Snapshot is an immutable, goroutine-safe delivery plan. Its revision is
// local to the Controller; progress from a previous connection or process
// must not be used with a new session.
type Snapshot struct {
	revision  uint64
	plans     []*sourcePlan
	bySource  map[sourceKey]*sourcePlan
	all       sourceIndex
	broadcast sourceIndex
	directed  map[string]sourceIndex
}

type sourcePlan struct {
	key     sourceKey
	routes  []route
	state   sourceState
	live    secretWireBody
	changed uint64
}

func (s *Snapshot) add(p *sourcePlan) {
	s.plans = append(s.plans, p)
	s.bySource[p.key] = p
}

// Revision is this plan's local, monotonically increasing revision.
func (s *Snapshot) Revision() uint64 {
	return s.revision
}

// SourceChangedAfter reports whether this Secret has a newer desired state
// than the revision a session is currently replaying.
func (s *Snapshot) SourceChangedAfter(namespace, name string, revision uint64) bool {
	return s.SourceRevision(SourceID{Namespace: namespace, Name: name}) > revision
}

// SourceRevision returns the revision of a source's last change, or zero if absent.
func (s *Snapshot) SourceRevision(id SourceID) uint64 {
	if p := s.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]; p != nil {
		return p.changed
	}
	return 0
}

// SourceID identifies a certificate source across snapshot revisions.
type SourceID struct {
	Namespace, Name string
}

// VisitSources scans source IDs in stable order, from (since, through] and
// strictly after after. A source superseded by a newer revision is left for
// the next scan, so callers can resume using a newer immutable snapshot.
func (s *Snapshot) VisitSources(since, through uint64, after SourceID, visit func(SourceID) error) error {
	scan := s.all.scan(since, through, after)
	for p := scan.next(); p != nil; p = scan.next() {
		if err := visit(p.key.id()); err != nil {
			return err
		}
	}
	return nil
}

// VisitNodeSources is VisitSources restricted to sources with current or
// historical routes for node. Broadcast and directed histories are merged
// in source order; a source with both scopes is visited only once.
func (s *Snapshot) VisitNodeSources(node string, since, through uint64, after SourceID, visit func(SourceID) error) error {
	if node == "" {
		return nil
	}
	broadcast := s.broadcast.scan(since, through, after)
	directed := s.directed[node].scan(since, through, after)
	for b, d := broadcast.next(), directed.next(); b != nil || d != nil; {
		var key sourceKey
		if b == nil || (d != nil && d.key.less(b.key)) {
			key = d.key
		} else {
			key = b.key
		}
		if err := visit(key.id()); err != nil {
			return err
		}
		if b != nil && b.key == key {
			b = broadcast.next()
		}
		if d != nil && d.key == key {
			d = directed.next()
		}
	}
	return nil
}

// Visit delivers the latest desired state of all sources changed after since,
// stopping on the first error. Replaying the same plan is safe.
func (s *Snapshot) Visit(node string, since uint64, send func(*beehivemodel.Message) error) error {
	return s.VisitNodeSources(node, since, s.revision, SourceID{}, func(id SourceID) error {
		return s.DeliverSource(node, id, send)
	})
}

// DeliverSource sends the ordered operations for a single Secret. The callback
// may retain or mutate its Secret body without affecting other deliveries.
func (s *Snapshot) DeliverSource(node string, id SourceID, send func(*beehivemodel.Message) error) error {
	return s.deliverSource(node, id, false, true, send)
}

// ErrDirectedUpdateWithheld means all applicable tombstones were handled, but
// the live key requires a connection with a verified node identity.
var ErrDirectedUpdateWithheld = errors.New("directed certificate update requires a verified node identity")

// DeliverNodeSource sends the ordered operations for a single Secret to the
// session transport. Directed updates require a verified node identity.
// Tombstones carry no certificate data and retain their usual routing.
func (s *Snapshot) DeliverNodeSource(node string, id SourceID, nodeBound bool, send func(*beehivemodel.Message) error) error {
	return s.deliverSource(node, id, true, nodeBound, send)
}

func (s *Snapshot) deliverSource(node string, id SourceID, wire, allowDirected bool, send func(*beehivemodel.Message) error) error {
	p := s.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]
	if node == "" || p == nil {
		return nil
	}
	current := p.state.route
	upsert := p.live != "" && current.matches(node)
	var lastDeleted route
	for _, r := range p.routes {
		if !r.matches(node) || (upsert && r.sameSuffix(current)) || r.sameSuffix(lastDeleted) {
			continue
		}
		// The legacy edge store uses the full suffix, but meta_v2 uses
		// only namespace/name. All exact old suffix deletes must run
		// before the live update so they cannot delete its meta_v2 row.
		tombstone := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: p.key.namespace, Name: p.key.name}}
		if !p.state.exists || p.state.managed {
			tombstone.TypeMeta = secretTypeMeta()
		}
		// If this name now belongs to a non-managed Secret, do not
		// touch its ns/name row in meta_v2. The untyped body is ignored
		// by meta_v2 but the full route still clears legacy app metadata.
		if err := sendSecret(node, r, beehivemodel.DeleteOperation, "", tombstone, send); err != nil {
			return err // Do not follow a failed tombstone with the live update.
		}
		lastDeleted = r
	}
	// Keep the live suffix out of the tombstones even when this connection
	// cannot receive its update. An unbound peer must not turn a live route
	// into a revocation just by connecting.
	if !upsert {
		return nil
	}
	if current.NodeScoped && !allowDirected {
		return ErrDirectedUpdateWithheld
	}
	if wire {
		return sendSecret(node, current, beehivemodel.UpdateOperation, p.state.version, p.live, send)
	}
	// Provide the legacy/public callback an independent, mutable Secret.
	var secret corev1.Secret
	if err := json.Unmarshal([]byte(p.live), &secret); err != nil {
		return fmt.Errorf("decode certificate source Secret %s/%s: %w", id.Namespace, id.Name, err)
	}
	return sendSecret(node, current, beehivemodel.UpdateOperation, p.state.version, &secret, send)
}

// secretWireBody holds an immutable encoding shared across recipients. It
// presents as a JSON object on the wire, rather than a quoted/base64 string.
// MarshalJSON returns independent bytes even to callbacks that call it
// directly; certificate material is not exposed as a mutable shared slice.
type secretWireBody string

func (body secretWireBody) MarshalJSON() ([]byte, error) { return []byte(body), nil }
func (secretWireBody) String() string                    { return "<certificate Secret>" }

func encodeLiveSecret(secret *corev1.Secret) (secretWireBody, error) {
	// Only TypeMeta is changed, so a shallow copy suffices for encoding.
	live := *secret
	live.TypeMeta = secretTypeMeta()
	data, err := json.Marshal(&live)
	if err != nil {
		return "", fmt.Errorf("encode certificate source Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return secretWireBody(data), nil
}

// sameSuffix compares the wire keys of routes for the same source. Scope is
// intentionally ignored: on a particular node both scopes use the same key.
func (r route) sameSuffix(other route) bool {
	return r.AppName == other.AppName && r.Domain == other.Domain
}

func secretTypeMeta() metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
}

func sendSecret(node string, r route, operation, version string, body interface{}, send func(*beehivemodel.Message) error) error {
	id := r.Name + commonconstants.ResourceSep + r.AppName + commonconstants.ResourceSep + r.Domain
	resource, err := messagelayer.BuildResource(node, r.Namespace, beehivemodel.ResourceTypeSecret, id)
	if err != nil {
		return err
	}
	return send(beehivemodel.NewMessage("").
		SetResourceVersion(version).
		BuildRouter(modules.EdgeControllerModuleName, constants.GroupResource, resource, operation).
		FillBody(body))
}
