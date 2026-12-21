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

func TestOnDemandTransportBlocksBothCheckpointCollections(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := srv.Client()
	c.Transport = objectSyncPointTransport(c.Transport)
	for _, tc := range []struct {
		method string
		path   string
		ok     bool
	}{
		{"GET", "objectsyncs", false},
		{"GET", "clusterobjectsyncs?watch=true", false},
		{"GET", "namespaces/default/objectsyncs?watch=true", false},
		{"DELETE", "namespaces/default/objectsyncs", false},
		{"GET", "namespaces/default/objectsyncs/n.uid", true},
		{"GET", "clusterobjectsyncs/n.uid", true},
		{"POST", "namespaces/default/objectsyncs", true},
		{"PUT", "namespaces/default/objectsyncs/n.uid/status", true},
		{"DELETE", "clusterobjectsyncs/n.uid", true},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+objectSyncAPIBase+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if (err == nil) != tc.ok {
			t.Fatalf("%s %s: got %v, want allowed=%v", tc.method, tc.path, err, tc.ok)
		}
		if resp != nil {
			resp.Body.Close()
		}
	}
	if seen := atomic.LoadInt32(&n); seen != 5 {
		t.Fatalf("server received %d requests, want 5", seen)
	}
}

func TestExtraNamespacePolicyWithPointTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	c := srv.Client()
	c.Transport = objectSyncScopeTransport("default", "e2e-probe")(objectSyncPointTransport(c.Transport))
	for _, ns := range []string{"default", "e2e-probe", "other"} {
		for _, tc := range []struct {
			verb, sub string
			allowed   bool
		}{
			{"GET", "/od-example", true}, {"POST", "", true}, {"PUT", "/od-example/status", true}, {"DELETE", "/od-example", true},
			{"GET", "", false}, {"GET", "?watch=true", false}, {"DELETE", "", false},
		} {
			url := srv.URL + objectSyncAPIBase + "namespaces/" + ns + "/objectsyncs" + tc.sub
			req, err := http.NewRequest(tc.verb, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if (err == nil) != (tc.allowed && ns != "other") {
				t.Fatalf("%s %s: %v", tc.verb, url, err)
			}
		}
	}
}
