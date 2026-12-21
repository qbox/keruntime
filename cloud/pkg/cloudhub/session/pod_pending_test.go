package session

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kt "k8s.io/client-go/testing"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
)

type pendingSource struct {
	pod     *corev1.Pod
	calls   int
	replace bool
}

func (s *pendingSource) PendingPod(_ context.Context, _ string, _ *common.NodeMessagePool, _ PendingPodReplay) (*corev1.Pod, error) {
	s.calls++
	p := s.pod.DeepCopy()
	if s.replace && s.calls > 1 {
		p.UID = "new"
	}
	return p, nil
}
func stalledPod() *corev1.Pod {
	p := checkpointPod()
	p.CreationTimestamp = metav1.NewTime(time.Now().Add(-3 * time.Minute))
	p.Spec.NodeName = "edge-1"
	p.ResourceVersion = "7"
	p.Status.Phase = corev1.PodPending
	return p
}
func TestPendingWithoutStatus(t *testing.T) {
	now := time.Now()
	if !PendingWithoutStatus(stalledPod(), now) {
		t.Fatal("missed assigned Pending pod")
	}
	for name, mod := range map[string]func(*corev1.Pod){
		"unbound":  func(p *corev1.Pod) { p.Spec.NodeName = "" },
		"young":    func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(now.Add(-119 * time.Second)) },
		"deleting": func(p *corev1.Pod) { p.DeletionTimestamp = &metav1.Time{Time: now} },
		"unknown":  func(p *corev1.Pod) { p.Status.Phase = corev1.PodUnknown },
		"running":  func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning },
		"reported": func(p *corev1.Pod) { p.Status.StartTime = &metav1.Time{Time: now} },
		"pulling":  func(p *corev1.Pod) { p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app"}} },
		"init":     func(p *corev1.Pod) { p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "setup"}} },
		"unscheduled": func(p *corev1.Pod) {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse}}
		},
	} {
		p := stalledPod()
		mod(p)
		if PendingWithoutStatus(p, now) {
			t.Errorf("unexpected candidate %s", name)
		}
	}
}
func TestPendingDelivery(t *testing.T) {
	for _, name := range []string{"missing", "zero", "confirmed", "deleted", "newer", "replaced", "lookupError", "canceled", "stale"} {
		t.Run(name, func(t *testing.T) {
			pod := stalledPod()
			obj := trackedDeleteRecord()
			if name != "confirmed" {
				if err := unstructured.SetNestedField(obj.Object, "0", "status", "objectResourceVersion"); err != nil {
					t.Fatal(err)
				}
			}
			var records []runtime.Object
			if name != "missing" {
				records = append(records, obj)
			}
			ns, conn, k := newCheckpointSession(t, records...)
			if name == "missing" {
				k.PrependReactor("create", "objectsyncs", func(a kt.Action) (bool, runtime.Object, error) {
					o := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
					o.SetUID("cp")
					o.SetResourceVersion("1")
					return false, nil, nil
				})
			}
			if name == "lookupError" {
				k.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) { return true, nil, errors.New("unavailable") })
			}
			s := &pendingSource{pod: pod, replace: name == "replaced"}
			r := PendingPodReplay{Source: s, Name: pod.Name, UID: pod.UID, Namespace: pod.Namespace}
			q := ns.nodeMessagePool.AckMessageQueue
			q.Add(r)
			switch name {
			case "deleted":
				enqueueAckMessage(ns.nodeMessagePool, onDemandMessage(model.DeleteOperation, "7", pod))
			case "newer":
				enqueueAckMessage(ns.nodeMessagePool, onDemandMessage(model.UpdateOperation, "8", pod))
			case "canceled":
				ns.cancelFunc()
			case "stale":
				ns.podReplayFloor = map[string]uint64{string(pod.UID): 8}
			}
			want := name == "missing" || name == "zero"
			if want {
				conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(m *model.Message) error {
					assertReplayPodDecodes(t, m, pod)
					if m.GetOperation() != model.UpdateOperation || m.GetResourceVersion() != "7" {
						t.Fatal("bad replay")
					}
					ns.ReceiveMessageAck(m.GetID())
					return nil
				})
			}
			consumeOne(t, ns)
			if !want {
				if len(ns.checkpointACKs) != 0 {
					t.Fatal("false ACK")
				}
				return
			}
			if len(ns.checkpointACKs) != 1 {
				t.Fatalf("missing ACK: actions=%d calls=%d", len(k.Actions()), s.calls)
			}
			ack := <-ns.checkpointACKs
			if ack.version != "7" || ack.record.UID != "cp" {
				t.Fatal("incorrect ACK fencing")
			}
			ns.persistCheckpoint(ack)
			q.Add(r)
			consumeOne(t, ns)
			if len(ns.checkpointACKs) != 0 {
				t.Fatal("replayed acknowledged Pod")
			}
		})
	}
}

func TestPendingTimeoutCannotConfirmDelivery(t *testing.T) {
	obj := trackedDeleteRecord()
	if err := unstructured.SetNestedField(obj.Object, "0", "status", "objectResourceVersion"); err != nil {
		t.Fatal(err)
	}
	ns, conn, api := newCheckpointSession(t, obj)
	pod := stalledPod()
	r := PendingPodReplay{Source: &pendingSource{pod: pod}, Name: pod.Name, UID: pod.UID, Namespace: pod.Namespace}
	ns.nodeMessagePool.AckMessageQueue.Add(r)
	conn.EXPECT().WriteMessageAsync(gomock.Any()).Return(nil).Times(3)
	for i := 0; i < 3; i++ {
		consumeOne(t, ns)
	}
	if len(ns.checkpointACKs) != 0 || ns.nodeMessagePool.AckMessageQueue.NumRequeues(r) != 0 {
		t.Fatal("unacknowledged replay persisted or retry budget not reset")
	}
	for _, a := range api.Actions() {
		if a.GetVerb() != "get" {
			t.Fatalf("unexpected %s after timeouts", a.GetVerb())
		}
	}
}
