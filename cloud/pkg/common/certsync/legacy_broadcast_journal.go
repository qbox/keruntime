package certsync

import (
	"context"
	"strconv"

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

// LegacyBroadcastJournalStatus distinguishes quota pressure from a failed
// reconciliation. Routes is the last successfully verified durable count.
type LegacyBroadcastJournalStatus struct {
	Healthy      bool
	QuotaBlocked bool
	Routes       int
}

// NewLegacyBroadcastJournal must be given a catalog namespace independent
// of the dedicated certificate stream. Only its workload namespace is observed.
// A zero maxRoutes does not cap historical routes.
func NewLegacyBroadcastJournal(catalogNS, sourceNS string, maxRoutes int, kube kubernetes.Interface, secrets corev1informer.SecretInformer, report func(LegacyBroadcastJournalStatus)) *LegacyBroadcastJournal {
	return &LegacyBroadcastJournal{
		sourceNS: sourceNS,
		controller: New(catalogNS, kube, secrets, WithSourceNamespaces([]string{sourceNS}),
			WithRouteLimit(maxRoutes), func(c *Controller) {
				c.historyOnly = true
				c.reportLegacyStatus = report
			}),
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

// LegacyBroadcastAdmission reports whether a journaled message can be sent,
// needs another check, is obsolete, or is blocked by the route quota.
type LegacyBroadcastAdmission uint8

const (
	LegacyBroadcastPending LegacyBroadcastAdmission = iota
	LegacyBroadcastAdmitted
	LegacyBroadcastSuperseded
	LegacyBroadcastQuotaBlocked
)

// Admission observes whether the existing legacy message's scope and UID
// are journaled. It returns no recipient or payload authority.
func (j *LegacyBroadcastJournal) Admission(s *corev1.Secret) LegacyBroadcastAdmission {
	if !j.Covers(s) {
		return LegacyBroadcastPending
	}
	c := j.controller
	c.mu.RLock()
	defer c.mu.RUnlock()
	want := stateOf(s)
	key := sourceKey{namespace: s.Namespace, name: s.Name}
	var p *sourcePlan
	if c.snapshot != nil {
		p = c.snapshot.bySource[key]
	}
	cur, err := c.lister.Secrets(s.Namespace).Get(s.Name)
	if err != nil {
		// NotFound alone can also mean that a new same-name Secret is
		// ahead of the informer. Discard only versions covered by an
		// authoritative observation of absence.
		if apierrors.IsNotFound(err) && p != nil && !p.state.exists {
			if rv := numericResourceVersion(want.version); rv != 0 && rv <= p.absentThrough {
				return LegacyBroadcastSuperseded
			}
		}
		return LegacyBroadcastPending
	}
	current := stateOf(cur)
	if current != want {
		// Kubernetes etcd resourceVersions are numeric. Do not discard a
		// message on a stale cache observation, or guess an opaque ordering.
		enqueuedRV, enqueuedErr := strconv.ParseUint(want.version, 10, 64)
		currentRV, currentErr := strconv.ParseUint(current.version, 10, 64)
		if (want.version != "" && current.version == want.version) ||
			(enqueuedErr == nil && currentErr == nil && currentRV > enqueuedRV) {
			return LegacyBroadcastSuperseded
		}
		return LegacyBroadcastPending
	}
	if !c.allowLive || c.snapshot == nil {
		return LegacyBroadcastPending
	}
	// Capacity is charged for an unregistered route, not for a Secret UID
	// or revision. An RV-only update on the same route still needs the
	// slow retry until a reconcile observes more capacity or an append.
	if blocked, ok := c.blocked[key]; ok && want.deliverable && blocked.state.route == want.route {
		return LegacyBroadcastQuotaBlocked
	}
	if p == nil || p.live == "" || p.state != want ||
		p.binding.UID != s.UID || p.binding.Route != p.state.route {
		return LegacyBroadcastPending
	}
	return LegacyBroadcastAdmitted
}

type LegacyBroadcastRevocations struct {
	plan    *Snapshot
	journal *LegacyBroadcastJournal
}

func (j *LegacyBroadcastJournal) Revocations() *LegacyBroadcastRevocations {
	c := j.controller
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.allowLive && c.snapshot != nil {
		return &LegacyBroadcastRevocations{plan: c.snapshot, journal: j}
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
	if p.state.deliverable && p.state.route.matches(node) && p.state.route.sameSuffix(r) {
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

// Admission rechecks a planned deletion immediately before the wire write.
// Only a published plan can supersede a revocation. The journal or informer
// may recover without changing the source revision, so a pending delete must retry.
func (p *LegacyBroadcastRevocations) Admission(node string, r LegacyBroadcastRevocation) LegacyBroadcastAdmission {
	c := p.journal.controller
	c.mu.RLock()
	defer c.mu.RUnlock()
	key := r.route.source()
	if c.snapshot == nil {
		return LegacyBroadcastPending
	}
	s := c.snapshot.bySource[key]
	if s == nil || s.changed > p.Revision() || !routeRetiredFor(s, r.route, node) {
		return LegacyBroadcastSuperseded
	}
	if !c.allowLive {
		return LegacyBroadcastPending
	}
	cur, err := c.lister.Secrets(key.namespace).Get(key.name)
	if apierrors.IsNotFound(err) {
		cur, err = nil, nil
	}
	if err != nil || stateOf(cur) != s.state {
		return LegacyBroadcastPending
	}
	return LegacyBroadcastAdmitted
}
