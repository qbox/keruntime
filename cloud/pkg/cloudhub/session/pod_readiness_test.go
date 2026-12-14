package session

import (
	"testing"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kt "k8s.io/client-go/testing"

	"github.com/kubeedge/beehive/pkg/core/model"
)

type testReadinessSource struct{ pod *corev1.Pod }

func (s *testReadinessSource) ReadinessPod(string, PodReadinessReplay) *corev1.Pod {
	return s.pod
}

func TestPodReadinessReplayUsesOnlyPointReadAndNormalUpdate(t *testing.T) {
	for _, tc := range []struct {
		name, confirmed, pending string
		disappears, wantWrite    bool
	}{
		{name: "missing checkpoint", wantWrite: true},
		{name: "same confirmed version", confirmed: "2", wantWrite: true},
		{name: "newer confirmed version", confirmed: "3"},
		{name: "pending delete", confirmed: "1", pending: model.DeleteOperation},
		{name: "newer workload queued", confirmed: "1", pending: model.UpdateOperation},
		{name: "removed during lookup", confirmed: "1", disappears: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var records []runtime.Object
			if tc.confirmed != "" {
				r := trackedDeleteRecord()
				if err := unstructured.SetNestedField(r.Object, tc.confirmed, "status", "objectResourceVersion"); err != nil {
					t.Fatal(err)
				}
				records = append(records, r)
			}
			ns, conn, kube := newCheckpointSession(t, records...)
			pod := checkpointPod()
			pod.ResourceVersion = "2"
			source := &testReadinessSource{pod}
			replay := PodReadinessReplay{Source: source, Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}
			pool := ns.nodeMessagePool
			if tc.disappears {
				kube.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
					source.pod = nil
					return false, nil, nil
				})
			}
			pool.AckMessageQueue.Add(replay)
			pool.AckMessageQueue.Add(replay)
			var workload *model.Message
			if tc.pending != "" {
				workload = onDemandMessage(tc.pending, "3", pod)
				enqueueAckMessage(pool, workload)
			}
			if tc.wantWrite {
				conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *model.Message) error {
					if wire.GetOperation() != model.UpdateOperation || wire.GetResourceVersion() != "2" || wire.GetResource() != "default/pod/media" || wire.GetContent() != pod {
						t.Fatal("unexpected readiness snapshot")
					}
					ns.ReceiveMessageAck(wire.GetID())
					return nil
				})
			}
			consumeOne(t, ns)
			actions := kube.Actions()
			if len(actions) != 1 || actions[0].GetVerb() != "get" || len(ns.checkpointACKs) != 0 {
				t.Fatalf("replay should only read its checkpoint: %v", actions)
			}
			if workload != nil {
				if got, err := pool.GetAckMessage(string(pod.UID)); err != nil || got != workload || pool.AckMessageQueue.Len() != 1 {
					t.Fatal("replay displaced the queued workload")
				}
			} else if pool.AckMessageQueue.Len() != 0 {
				t.Fatal("duplicate replay did not coalesce")
			}
		})
	}
}
