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
	historyOnly bool
	revision    uint64
	plans       []*sourcePlan
	bySource    map[sourceKey]*sourcePlan
	broadcast   sourceIndex
	directed    map[string]sourceIndex
}

type sourcePlan struct {
	key           sourceKey
	routes        []route
	state         sourceState
	live          secretWireBody
	changed       uint64
	binding       binding
	preserved     route  // Current edge cache to leave untouched on rejected relabel; never replayed.
	absentThrough uint64 // A journal source was absent in an authoritative list at this revision.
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

// VisitNodeSources scans sources with current or historical routes for node
// in (since, through], strictly after after, in stable source order. Broadcast
// and directed histories are merged, visiting each source only once.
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

// ErrDirectedUpdateWithheld means all applicable tombstones were handled, but
// the live key requires a connection with a verified node identity.
var ErrDirectedUpdateWithheld = errors.New("directed certificate update requires a verified node identity")

// DeliverNodeSource sends the ordered operations for a single Secret to the
// session transport. Directed updates require a verified node identity.
// Tombstones carry no certificate data and retain their usual routing.
func (s *Snapshot) DeliverNodeSource(node string, id SourceID, nodeBound bool, send func(*beehivemodel.Message) error) error {
	if s.historyOnly {
		return errors.New("history-only certificate snapshot cannot deliver Secrets")
	}
	p := s.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]
	if node == "" || p == nil {
		return nil
	}
	current := p.state.route
	upsert := p.live != "" && current.matches(node)
	keep := upsert
	keptRoute := current
	if !upsert && p.preserved.AppName != "" && p.preserved.matches(node) {
		keep, keptRoute = true, p.preserved
	}
	// While the source is withheld, keep both the last locally admitted
	// suffix and a different still-applicable binding from the catalog.
	// Replicas can legitimately disagree during a concurrent registration.
	keepBinding := keep && !upsert && p.binding.preserves(p.state) && p.binding.Route.matches(node)
	var lastDeleted route
	for _, r := range p.routes {
		if !r.matches(node) || (keep && r.sameSuffix(keptRoute)) || (keepBinding && r.sameSuffix(p.binding.Route)) || r.sameSuffix(lastDeleted) {
			continue
		}
		// The legacy store keys certificates by full suffix. meta_v2
		// only knows namespace/name, so type a tombstone only if that
		// row is no longer desired on this node. A live update might
		// be gated by readiness/binding, superseded or never ACKed.
		// An untyped body still clears the exact legacy key, without
		// touching a live managed row or an unmanaged replacement.
		tombstone := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: p.key.namespace, Name: p.key.name}}
		if !keep && (!p.state.exists || p.state.managed) {
			tombstone.TypeMeta = secretTypeMeta()
		}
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
	if current.NodeScoped && !nodeBound {
		return ErrDirectedUpdateWithheld
	}
	return sendSecret(node, current, beehivemodel.UpdateOperation, p.state.version, p.live, send)
}

// secretWireBody holds an immutable encoding shared across recipients. It
// presents as a JSON object on the wire, rather than a quoted/base64 string.
// MarshalJSON returns independent bytes even to callbacks that call it
// directly; certificate material is not exposed as a mutable shared slice.
type secretWireBody string

func (body secretWireBody) MarshalJSON() ([]byte, error) { return []byte(body), nil }
func (secretWireBody) String() string                    { return "<certificate Secret>" }

func encodeLiveSecret(secret *corev1.Secret) (secretWireBody, error) {
	// Use only the data keys understood by AppSD or Kubernetes TLS.
	// Do not send unrelated data, annotations (which can embed source
	// Secret contents), or StringData through the broadcast stream.
	live := corev1.Secret{
		TypeMeta: secretTypeMeta(),
		ObjectMeta: metav1.ObjectMeta{
			Namespace: secret.Namespace, Name: secret.Name, UID: secret.UID,
			ResourceVersion: secret.ResourceVersion, Labels: secret.Labels,
		},
		Type: secret.Type,
		Data: make(map[string][]byte, 6),
	}
	keys := []string{"cert", "key", "ttl", "expireAt"}
	if secret.Type == corev1.SecretTypeTLS {
		keys = append(keys, corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
	}
	for _, key := range keys {
		if value, ok := secret.Data[key]; ok {
			live.Data[key] = value
		}
	}
	// Existing AppSD consumers recognize the cert/key aliases. Treat the
	// pair atomically: never combine one legacy field with an unrelated TLS key.
	if secret.Type == corev1.SecretTypeTLS && (len(live.Data["cert"]) == 0 || len(live.Data["key"]) == 0) {
		live.Data["cert"], live.Data["key"] = live.Data[corev1.TLSCertKey], live.Data[corev1.TLSPrivateKeyKey]
	}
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
