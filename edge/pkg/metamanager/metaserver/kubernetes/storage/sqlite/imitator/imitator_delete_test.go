package imitator

import (
	"context"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kubeedge/kubeedge/edge/mocks/beego"
	"github.com/kubeedge/kubeedge/edge/pkg/common/dbm"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

func TestLocalPodDeleteDoesNotPublishAFabricatedCloudRevision(t *testing.T) {
	mock := gomock.NewController(t)
	ormer := beego.NewMockOrmer(mock)
	query := beego.NewMockQuerySeter(mock)
	previous := dbm.DBAccess
	dbm.DBAccess = ormer
	defer func() { dbm.DBAccess = previous }()
	const key = "/core/v1/pods/default/pod"
	const value = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod","namespace":"default","uid":"old","resourceVersion":"100"}}`
	ormer.EXPECT().QueryTable(v2.NewMetaTableName).Return(query).Times(2)
	query.EXPECT().Filter("key", key).Return(query).Times(2)
	query.EXPECT().All(gomock.Any()).SetArg(0, []v2.MetaV2{{ResourceVersion: 100, Value: value}}).Return(int64(1), nil)
	query.EXPECT().Filter("value", value).Return(query)
	query.EXPECT().Delete().Return(int64(1), nil)

	s := newV2Client()
	s.SetRevision(uint64(200))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := s.Watch(ctx, key, 200)
	done := make(chan error, 1)
	go func() {
		done <- s.DeletePodByUID(ctx, corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod", UID: "old"},
		})
	}()
	select {
	case event := <-events:
		if event.Type != watch.Error || !apierrors.IsResourceExpired(apierrors.FromObject(event.Object)) {
			t.Fatalf("expected the watch to relist, got %#v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("local deletion did not notify the watch")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("local deletion did not complete")
	}
	if rv := s.GetRevision(); rv != 200 {
		t.Fatalf("local deletion changed the cloud cursor to %d", rv)
	}
}

func TestDeletePodWithoutV2RowOnlyAdvancesRevisionForCloudDelete(t *testing.T) {
	for _, tc := range []struct {
		name       string
		incomingRV string
		wantRV     uint64
	}{
		{name: "local deletion requires relist", wantRV: 200},
		{name: "cloud deletion publishes its real RV", incomingRV: "201", wantRV: 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := gomock.NewController(t)
			ormer := beego.NewMockOrmer(mock)
			query := beego.NewMockQuerySeter(mock)
			previous := dbm.DBAccess
			dbm.DBAccess = ormer
			defer func() { dbm.DBAccess = previous }()
			const key = "/core/v1/pods/default/pod"
			ormer.EXPECT().QueryTable(v2.NewMetaTableName).Return(query)
			query.EXPECT().Filter("key", key).Return(query)
			query.EXPECT().All(gomock.Any()).Return(int64(0), nil)

			s := newV2Client()
			s.SetRevision(uint64(200))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			events := s.Watch(ctx, key, 200)
			done := make(chan error, 1)
			go func() {
				done <- s.DeletePodByUID(ctx, corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "pod", UID: "old", ResourceVersion: tc.incomingRV,
				}})
			}()
			select {
			case event := <-events:
				if tc.incomingRV == "" {
					if event.Type != watch.Error || !apierrors.IsResourceExpired(apierrors.FromObject(event.Object)) {
						t.Fatalf("expected relist, got %#v", event)
					}
				} else {
					pod, ok := event.Object.(*unstructured.Unstructured)
					if event.Type != watch.Deleted || !ok || pod.GetResourceVersion() != tc.incomingRV {
						t.Fatalf("expected the authoritative deletion, got %#v", event)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("deletion did not notify the watch")
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("deletion did not complete")
			}
			if rv := s.GetRevision(); rv != tc.wantRV {
				t.Fatalf("cloud cursor = %d, want %d", rv, tc.wantRV)
			}
		})
	}
}
