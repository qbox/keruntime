package client

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestObjectSyncNamespaceTransport(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := srv.Client()
	c.Transport = objectSyncScopeTransport("workload")(c.Transport)
	for _, tc := range []struct {
		path string
		ok   bool
	}{
		{objectSyncAPIBase + "objectsyncs", false},
		{objectSyncAPIBase + "objectsyncs?watch=true", false},
		{objectSyncAPIBase + "namespaces/synthetic-scale/objectsyncs?limit=500", false},
		{objectSyncAPIBase + "namespaces/synthetic-scale/objectsyncs/node.uid/status", false},
		{objectSyncAPIBase + "namespaces/workload/objectsyncs?limit=500", true},
		{objectSyncAPIBase + "namespaces/workload/objectsyncs?watch=true", true},
		{objectSyncAPIBase + "namespaces/workload/objectsyncs/node.uid/status", true},
		{objectSyncAPIBase + "clusterobjectsyncs?watch=true", true},
		{"/api/v1/namespaces/workload/pods", true},
	} {
		resp, err := c.Get(srv.URL + tc.path)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: got %v, want allowed=%v", tc.path, err, tc.ok)
		}
		if resp != nil {
			resp.Body.Close()
		}
	}
	if seen := atomic.LoadInt32(&n); seen != 5 {
		t.Fatalf("server received %d requests, want 5", seen)
	}
}
