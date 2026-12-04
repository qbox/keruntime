/*
Copyright 2019 The KubeEdge Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

   http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package utils

import (
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestWaitForReplacementPodRunning(t *testing.T) {
	old := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "edge-1", UID: "old"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	pending := old.DeepCopy()
	pending.UID = "new"
	pending.Status.Phase = corev1.PodPending
	terminating := old.DeepCopy()
	terminating.UID = "transient"
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	replacement := pending.DeepCopy()
	replacement.Status.Phase = corev1.PodRunning
	sequence := []*corev1.Pod{old, nil, pending, terminating, replacement}
	client := fake.NewSimpleClientset()
	calls := 0
	client.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if calls >= len(sequence) {
			return true, nil, errors.New("continued polling after a running replacement appeared")
		}
		pod := sequence[calls]
		calls++
		if pod == nil {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, old.Name)
		}
		return true, pod, nil
	})
	got, err := WaitForReplacementPodRunning(client.CoreV1().Pods(old.Namespace), old, time.Millisecond, time.Second)
	if err != nil || got == nil || got.UID != replacement.UID || calls != len(sequence) {
		t.Fatalf("got %v, %v after %d polls, wanted running replacement", got, err, calls)
	}
}
