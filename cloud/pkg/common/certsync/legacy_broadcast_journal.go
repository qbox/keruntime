package certsync

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1informer "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

const legacyBroadcastApp = "miku-agent"

func legacyBroadcastRoute(r route) bool {
	return !r.NodeScoped && r.AppName == legacyBroadcastApp
}

// LegacyBroadcastJournal records routes for checkpoint suppression on the
// existing delivery path. It cannot produce a live Secret message, and it
// does not take ownership of, or authorize, any legacy Secret delivery.
type LegacyBroadcastJournal struct {
	controller *Controller
	sourceNS   string
}

// NewLegacyBroadcastJournal must be given a catalog namespace independent
// of the dedicated certificate stream. Only its workload namespace is observed.
func NewLegacyBroadcastJournal(catalogNS, sourceNS string, kube kubernetes.Interface, secrets corev1informer.SecretInformer, report func(bool)) *LegacyBroadcastJournal {
	return &LegacyBroadcastJournal{
		sourceNS: sourceNS,
		controller: New(catalogNS, kube, secrets, WithSourceNamespaces([]string{sourceNS}),
			WithRouteLimit(10000), WithStatusReporter(report),
			func(c *Controller) { c.historyOnly = true }),
	}
}

func (j *LegacyBroadcastJournal) Run(ctx context.Context) { j.controller.Run(ctx) }

func (j *LegacyBroadcastJournal) Covers(s *corev1.Secret) bool {
	if s == nil || s.Namespace != j.sourceNS || s.UID == "" || !Managed(s) {
		return false
	}
	_, directed := s.Labels[constants.NodeName]
	return !directed && s.Labels[constants.AppName] == legacyBroadcastApp
}

// Admit asks only whether a matching broadcast route and source UID have
// been recorded durably. The caller still uses the original legacy message.
func (j *LegacyBroadcastJournal) Admit(s *corev1.Secret) bool {
	if !j.Covers(s) {
		return false
	}
	c := j.controller
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.allowLive || c.snapshot == nil {
		return false
	}
	p := c.snapshot.bySource[sourceKey{namespace: s.Namespace, name: s.Name}]
	if p == nil || p.live == "" || p.state != stateOf(s) ||
		p.binding.UID != s.UID || p.binding.Route != p.state.route {
		return false
	}
	current, err := c.lister.Secrets(s.Namespace).Get(s.Name)
	return err == nil && stateOf(current) == p.state
}

type LegacyBroadcastRevocations struct {
	plan    *Snapshot
	journal *LegacyBroadcastJournal
}

func (j *LegacyBroadcastJournal) Revocations() *LegacyBroadcastRevocations {
	if s := j.controller.Snapshot(); s != nil {
		return &LegacyBroadcastRevocations{plan: s, journal: j}
	}
	return nil
}

func (p *LegacyBroadcastRevocations) Revision() uint64 { return p.plan.Revision() }

func (p *LegacyBroadcastRevocations) SourceRevision(id SourceID) uint64 {
	return p.plan.SourceRevision(id)
}

func (p *LegacyBroadcastRevocations) VisitNodeSources(node string, since, through uint64, after SourceID, visit func(SourceID) error) error {
	return p.plan.VisitNodeSources(node, since, through, after, visit)
}

// LegacyBroadcastRevocation represents one exact, public route. Its wire
// encoding is always an untyped, keyless deletion, never an upsert or a
// namespace/name-wide typed deletion.
type LegacyBroadcastRevocation struct {
	route route
}

func (r LegacyBroadcastRevocation) Source() SourceID { return r.route.source().id() }

func (r LegacyBroadcastRevocation) Message(node string, send func(*beehivemodel.Message) error) error {
	tombstone := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.route.Namespace, Name: r.route.Name}}
	return sendSecret(node, r.route, beehivemodel.DeleteOperation, "", tombstone, send)
}

func routeRetiredFor(p *sourcePlan, r route, node string) bool {
	if p == nil || !legacyBroadcastRoute(r) || node == "" {
		return false
	}
	// Never clear a route still used by the same node, including a directed
	// replacement or an incomplete rotation that preserves the previous key.
	if p.state.exists && p.state.route.matches(node) && p.state.route.sameSuffix(r) {
		return false
	}
	if p.preserved.AppName != "" && p.preserved.matches(node) && p.preserved.sameSuffix(r) {
		return false
	}
	if p.binding.preserves(p.state) && p.binding.Route.matches(node) && p.binding.Route.sameSuffix(r) {
		return false
	}
	return true
}

func (p *LegacyBroadcastRevocations) Visit(node string, id SourceID, visit func(LegacyBroadcastRevocation) error) error {
	s := p.plan.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]
	if s == nil {
		return nil
	}
	for _, r := range s.routes {
		if routeRetiredFor(s, r, node) {
			if err := visit(LegacyBroadcastRevocation{route: r}); err != nil {
				return err
			}
		}
	}
	return nil
}

// StillRetired rechecks the authoritative plan and local source observation
// immediately before a keyless delete is sent.
func (p *LegacyBroadcastRevocations) StillRetired(node string, r LegacyBroadcastRevocation) bool {
	c := p.journal.controller
	c.mu.RLock()
	defer c.mu.RUnlock()
	key := r.route.source()
	if !c.allowLive || c.snapshot == nil || c.snapshot.SourceRevision(key.id()) > p.Revision() {
		return false
	}
	s := c.snapshot.bySource[key]
	if !routeRetiredFor(s, r.route, node) {
		return false
	}
	cur, err := c.lister.Secrets(key.namespace).Get(key.name)
	if apierrors.IsNotFound(err) {
		return !s.state.exists
	}
	return err == nil && stateOf(cur) == s.state
}
