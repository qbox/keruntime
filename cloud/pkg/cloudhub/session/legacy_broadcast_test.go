package session

import (
	"context"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	edgeconst "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestLegacyBroadcastNewDomainsAndFirstJoinDoNotTouchObjectSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(kube, 0)
	journal := certsync.NewLegacyBroadcastJournal("history", "default", kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	secret := func(name, uid string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default", UID: types.UID(uid), ResourceVersion: "1",
				Labels: map[string]string{edgeconst.ConfigType: edgeconst.Native, edgeconst.AppName: "miku-agent", edgeconst.Domain: name + ".invalid"},
			},
			Data: map[string][]byte{"cert": []byte("synthetic-cert"), "key": []byte("synthetic-key")},
		}
	}
	existing, newDomain := secret("existing", "source-1"), secret("fresh", "source-2")
	for i, obj := range []*corev1.Secret{existing, newDomain} {
		_, err := kube.CoreV1().Secrets("default").Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return journal.Admit(obj), nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, node := range []string{"edge-existing", "edge-first-join"} {
			ns, conn, checkpoints := newCheckpointSession(t)
			ns.nodeID = node
			ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal})
			op := beehivemodel.InsertOperation
			if i == 1 && node == "edge-existing" {
				op = beehivemodel.UpdateOperation // new domain observed by an existing node
			}
			key := "default/secret/" + obj.Name + "/miku-agent/" + obj.Name + ".invalid"
			msg := beehivemodel.NewMessage("").SetResourceVersion("1").
				BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/"+node+"/"+key, op).FillBody(obj)
			enqueueAckMessage(ns.nodeMessagePool, msg)
			conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *beehivemodel.Message) error {
				if wire.GetResource() != key || wire.GetOperation() != op ||
					wire.Content != obj {
					t.Fatal("legacy bookkeeping changed the original wire delivery")
				}
				ns.ReceiveMessageAck(wire.GetID())
				return nil
			}).Times(1)
			consumeOne(t, ns)
			if len(checkpoints.Actions()) != 0 || len(ns.checkpointACKs) != 0 {
				t.Fatal("a journaled certificate wrote or queried a per-node checkpoint")
			}
		}
	}
}
