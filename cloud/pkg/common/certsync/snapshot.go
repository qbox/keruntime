package certsync

import (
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
	revision uint64
	plans    []*sourcePlan
	bySource map[sourceKey]*sourcePlan
}

type sourcePlan struct {
	key     sourceKey
	routes  []route
	state   sourceState
	live    *corev1.Secret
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
	p := s.bySource[sourceKey{namespace: namespace, name: name}]
	return p != nil && p.changed > revision
}

// SourceID identifies a certificate source across snapshot revisions.
type SourceID struct {
	Namespace, Name string
}

// VisitSources scans source IDs in stable order, from (since, through] and
// strictly after after. A source superseded by a newer revision is left for
// the next scan, so callers can resume using a newer immutable snapshot.
func (s *Snapshot) VisitSources(since, through uint64, after SourceID, visit func(SourceID) error) error {
	for _, p := range s.plans {
		if p.changed <= since || p.changed > through || p.key.namespace < after.Namespace ||
			(p.key.namespace == after.Namespace && p.key.name <= after.Name) {
			continue
		}
		if err := visit(SourceID{Namespace: p.key.namespace, Name: p.key.name}); err != nil {
			return err
		}
	}
	return nil
}

// Visit delivers the latest desired state of all sources changed after since,
// stopping on the first error. Replaying the same plan is safe.
func (s *Snapshot) Visit(node string, since uint64, send func(*beehivemodel.Message) error) error {
	return s.VisitSources(since, s.revision, SourceID{}, func(id SourceID) error {
		return s.DeliverSource(node, id, send)
	})
}

// DeliverSource sends the ordered operations for a single Secret. A failed
// deletion must not be followed by the upsert for that same source.
func (s *Snapshot) DeliverSource(node string, id SourceID, send func(*beehivemodel.Message) error) error {
	p := s.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]
	if node == "" || p == nil {
		return nil
	}
	current := p.state.route
	upsert := p.live != nil && current.matches(node)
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
		if err := sendSecret(node, r, beehivemodel.DeleteOperation, tombstone, send); err != nil {
			return err
		}
		lastDeleted = r
	}
	if upsert {
		secret := p.live.DeepCopy()
		secret.TypeMeta = secretTypeMeta()
		if err := sendSecret(node, current, beehivemodel.UpdateOperation, secret, send); err != nil {
			return err
		}
	}
	return nil
}

// sameSuffix compares the wire keys of routes for the same source. Scope is
// intentionally ignored: on a particular node both scopes use the same key.
func (r route) sameSuffix(other route) bool {
	return r.AppName == other.AppName && r.Domain == other.Domain
}

func secretTypeMeta() metav1.TypeMeta {
	return metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
}

func sendSecret(node string, r route, operation string, secret *corev1.Secret, send func(*beehivemodel.Message) error) error {
	id := r.Name + commonconstants.ResourceSep + r.AppName + commonconstants.ResourceSep + r.Domain
	resource, err := messagelayer.BuildResource(node, r.Namespace, beehivemodel.ResourceTypeSecret, id)
	if err != nil {
		return err
	}
	return send(beehivemodel.NewMessage("").
		SetResourceVersion(secret.ResourceVersion).
		BuildRouter(modules.EdgeControllerModuleName, constants.GroupResource, resource, operation).
		FillBody(secret))
}
