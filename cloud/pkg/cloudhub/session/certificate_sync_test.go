package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	edgeconst "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	syncclient "github.com/kubeedge/kubeedge/pkg/client/clientset/versioned/fake"
	mockconn "github.com/kubeedge/viaduct/pkg/conn/testing"
)

func TestCertificateDeliveryUsesEdgeACKWithoutObjectSync(t *testing.T) {
	for _, op := range []string{beehivemodel.UpdateOperation, beehivemodel.DeleteOperation} {
		t.Run(op, func(t *testing.T) {
			const node = "edge-1"
			kubeSync := syncclient.NewSimpleClientset()
			conn := mockconn.NewMockConnection(gomock.NewController(t))
			ns := NewNodeSession(node, "project", "cloud", conn, time.Minute, common.InitNodeMessagePool(node), kubeSync)
			ns.WithCertificateSync(nil, nil, nil) // exercising the delivery path, not the plan poller
			ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateNodeReady }})
			conn.EXPECT().Close().Return(nil)
			defer ns.Terminating()
			resource := "default/secret/domain-cert/app/example.com"
			msg := beehivemodel.NewMessage("").SetResourceVersion("42").
				BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/"+node+"/"+resource, op).
				FillBody(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "domain-cert", UID: "secret-uid"}})
			conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(sent *beehivemodel.Message) error {
				if sent.GetResource() != resource || sent.GetOperation() != op {
					t.Errorf("unexpected edge message: %s %s", sent.GetOperation(), sent.GetResource())
				}
				// Duplicate ACKs for a retry must not close the same channel twice.
				var done sync.WaitGroup
				for i := 0; i < 2; i++ {
					done.Add(1)
					go func() { defer done.Done(); ns.ReceiveMessageAck(sent.GetID()) }()
				}
				done.Wait()
				return nil
			})
			if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1, false); err != nil {
				t.Fatal(err)
			}
			if actions := kubeSync.Actions(); len(actions) != 0 {
				t.Errorf("certificate ACK unexpectedly touched ObjectSync API: %v", actions)
			}
		})
	}
}

func TestCertificateWriteErrorClosesSession(t *testing.T) {
	conn := mockconn.NewMockConnection(gomock.NewController(t))
	ns := NewNodeSession("edge-1", "project", "cloud", conn, time.Minute, common.InitNodeMessagePool("edge-1"), nil)
	ns.WithCertificateSync(nil, nil, nil)
	ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateNodeReady }})
	msg := beehivemodel.NewMessage("").FillBody(&corev1.Secret{})
	writeErr := errors.New("transport closed")
	conn.EXPECT().WriteMessageAsync(msg).Return(writeErr)
	conn.EXPECT().Close().Return(nil)
	if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1, false); !errors.Is(err, writeErr) {
		t.Fatalf("got %v, want transport error", err)
	}
	if ns.ctx.Err() == nil || ns.GetTerminateErr() != TransportErr {
		t.Fatal("certificate stream left a broken connection active")
	}
}

func TestCertificateWithholdsWireWriteWhileIneligible(t *testing.T) {
	conn := mockconn.NewMockConnection(gomock.NewController(t))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ns := newNodeSession(ctx, "edge-1", "p", "cloud", conn, time.Minute, common.InitNodeMessagePool("edge-1"), nil)
	conn.EXPECT().Close().Return(nil)
	defer ns.Terminating()
	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	ns.WithCertificateSync(nil, limiter, rate.NewLimiter(rate.Every(time.Hour), 1))
	for _, status := range []CertificateAccessStatus{CertificateUnauthenticated, CertificateExpired, CertificateNodeIneligible, CertificateNodeNotReady} {
		ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return status }})
		for _, operation := range []string{beehivemodel.UpdateOperation, beehivemodel.DeleteOperation} {
			msg := beehivemodel.NewMessage("").BuildRouter("", "", "node/edge-1/default/secret/cert/app/domain", operation)
			want := errCertificateIneligible
			if status == CertificateNodeNotReady {
				if operation == beehivemodel.DeleteOperation {
					continue // Covered after checks that nothing spent the limiter token.
				}
				want = errCertificateNotReady
			}
			if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1, true); !errors.Is(err, want) {
				t.Fatalf("status=%v operation=%v: got %v, want %v", status, operation, err, want)
			}
		}
	}
	// The authorized revocation must still have the one available rate token.
	ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateNodeNotReady }})
	msg := beehivemodel.NewMessage("").BuildRouter("", "", "node/edge-1/default/secret/cert/app/domain", beehivemodel.DeleteOperation)
	conn.EXPECT().WriteMessageAsync(msg).DoAndReturn(func(sent *beehivemodel.Message) error {
		ns.ReceiveMessageAck(sent.GetID())
		return nil
	})
	if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1, true); err != nil {
		t.Fatalf("NotReady node did not receive revocation: %v", err)
	}
}

func TestACKWaitStopsOnSessionCancellation(t *testing.T) {
	conn := mockconn.NewMockConnection(gomock.NewController(t))
	ns := NewNodeSession("edge-1", "project", "cloud", conn, time.Minute, common.InitNodeMessagePool("edge-1"), nil)
	defer ns.cancelFunc()
	msg := beehivemodel.NewMessage("")
	conn.EXPECT().WriteMessageAsync(msg).DoAndReturn(func(*beehivemodel.Message) error {
		ns.cancelFunc()
		return nil // Edge has not acknowledged; the connection closed during the write.
	})
	if err := ns.writeWithAck(msg, nil, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want cancellation", err)
	}
	if _, pending := ns.ackMessageCache.Load(msg.GetID()); pending {
		t.Fatal("canceled delivery leaked a pending ACK")
	}
}

func TestCertificatePendingTombstoneProtectsUnmanagedReplacement(t *testing.T) {
	client := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(client, 0)
	informer := factory.Core().V1().Secrets()
	ctl := certsync.New("catalog", client, informer)
	id := certsync.SourceID{Namespace: "default", Name: "cert"}
	replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: id.Namespace, Name: id.Name}}
	if err := informer.Informer().GetStore().Add(replacement); err != nil {
		t.Fatal(err)
	}
	c := mockconn.NewMockConnection(gomock.NewController(t))
	ns := NewNodeSession("edge", "project", "cloud", c, time.Minute, common.InitNodeMessagePool("edge"), nil)
	ns.WithCertificateSync(ctl, nil, nil)
	ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateNodeReady }})
	c.EXPECT().Close().Return(nil)
	defer ns.Terminating()

	tombstone := &corev1.Secret{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, ObjectMeta: replacement.ObjectMeta}
	msg := beehivemodel.NewMessage("").BuildRouter("", "", "node/edge/default/secret/cert/app/old", beehivemodel.DeleteOperation).FillBody(tombstone)
	c.EXPECT().WriteMessageAsync(msg).DoAndReturn(func(sent *beehivemodel.Message) error {
		if tombstone.TypeMeta != (metav1.TypeMeta{}) {
			t.Fatal("late typed delete would erase the legacy replacement")
		}
		if sent.GetResource() != "default/secret/cert/app/old" {
			t.Fatalf("lost exact legacy delete route: %q", sent.GetResource())
		}
		ns.ReceiveMessageAck(sent.GetID())
		return nil
	})
	if err := ns.deliverCertificate(msg, id, 1, false); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyACKCancellationIsNotATransportError(t *testing.T) {
	c := mockconn.NewMockConnection(gomock.NewController(t))
	pool := common.InitNodeMessagePool("edge")
	ns := NewNodeSession("edge", "project", "cloud", c, time.Minute, pool, nil)
	c.EXPECT().Close().Return(nil)
	defer ns.Terminating()
	msg := beehivemodel.NewMessage("").SetResourceVersion("5").
		BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge/default/configmap/test", beehivemodel.UpdateOperation).
		FillBody(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test", UID: "configmap-uid"}})
	key, err := common.AckMessageKeyFunc(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.AckMessageStore.Add(msg); err != nil {
		t.Fatal(err)
	}
	pool.AckMessageQueue.Add(key)
	c.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(*beehivemodel.Message) error {
		ns.cancelFunc()
		return nil
	})
	if exit, err := ns.syncAckMessage(); !exit || err != nil || ns.GetTerminateErr() == TransportErr {
		t.Fatalf("normal ACK cancellation: exit=%v error=%v reason=%v", exit, err, ns.GetTerminateErr())
	}
}

func TestExpiredCertificateClosesItsSession(t *testing.T) {
	c := mockconn.NewMockConnection(gomock.NewController(t))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ns := newNodeSession(ctx, "edge", "project", "cloud", c, time.Minute, common.InitNodeMessagePool("edge"), nil)
	ns.WithCertificateSync(nil, nil, nil)
	ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateExpired }})
	c.EXPECT().Close().Return(nil)
	ns.syncCertificates()
	if ns.GetTerminateErr() != CertificateExpiredErr || ns.ctx.Err() != context.Canceled {
		t.Fatal("expired client was not disconnected to allow a new TLS handshake")
	}
}

func TestCertificateRevocationUsesReservedBudget(t *testing.T) {
	c := mockconn.NewMockConnection(gomock.NewController(t))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ns := newNodeSession(ctx, "edge", "project", "cloud", c, time.Minute, common.InitNodeMessagePool("edge"), nil)
	upserts := rate.NewLimiter(rate.Every(time.Hour), 1)
	upserts.Allow() // Replay has used all the update tokens.
	ns.WithCertificateSync(nil, upserts, nil, rate.NewLimiter(1, 1))
	ns.SetCertificateAccess(CertificateAccess{Check: func() CertificateAccessStatus { return CertificateNodeReady }})
	c.EXPECT().Close().Return(nil)
	defer ns.Terminating()
	msg := beehivemodel.NewMessage("").BuildRouter("", "", "node/edge/default/secret/cert/app/domain", beehivemodel.DeleteOperation)
	c.EXPECT().WriteMessageAsync(msg).DoAndReturn(func(sent *beehivemodel.Message) error {
		ns.ReceiveMessageAck(sent.GetID())
		return nil
	})
	if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1, false); err != nil {
		t.Fatal(err)
	}
}
