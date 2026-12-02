package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
			ns.WithCertificateSync(nil, nil) // exercising the delivery path, not the plan poller
			ns.SetCertificateEligibility(func() bool { return true })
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
			if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1); err != nil {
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
	ns.WithCertificateSync(nil, nil)
	ns.SetCertificateEligibility(func() bool { return true })
	msg := beehivemodel.NewMessage("").FillBody(&corev1.Secret{})
	writeErr := errors.New("transport closed")
	conn.EXPECT().WriteMessageAsync(msg).Return(writeErr)
	conn.EXPECT().Close().Return(nil)
	if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1); !errors.Is(err, writeErr) {
		t.Fatalf("got %v, want transport error", err)
	}
	if ns.ctx.Err() == nil || ns.GetTerminateErr() != TransportErr {
		t.Fatal("certificate stream left a broken connection active")
	}
}

func TestCertificateWithholdsWireWriteWhileIneligible(t *testing.T) {
	conn := mockconn.NewMockConnection(gomock.NewController(t))
	ns := NewNodeSession("edge-1", "p", "cloud", conn, time.Minute, common.InitNodeMessagePool("edge-1"), nil)
	conn.EXPECT().Close().Return(nil)
	defer ns.Terminating()
	ns.WithCertificateSync(nil, nil)
	for _, eligible := range []func() bool{nil, func() bool { return false }} {
		ns.SetCertificateEligibility(eligible)
		msg := beehivemodel.NewMessage("").FillBody(&corev1.Secret{})
		if err := ns.deliverCertificate(msg, certsync.SourceID{}, 1); !errors.Is(err, errCertificateIneligible) {
			t.Fatalf("got %v, want ineligible", err)
		}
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
