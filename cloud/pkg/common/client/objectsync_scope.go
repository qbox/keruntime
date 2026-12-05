package client

import (
	"fmt"
	"net/http"
	"strings"

	"k8s.io/klog/v2"
)

const objectSyncAPIBase = "/apis/reliablesyncs.kubeedge.io/v1alpha1/"

type objectSyncScopeRoundTripper struct {
	next      http.RoundTripper
	namespace string
}

func objectSyncScopeTransport(namespace string) func(http.RoundTripper) http.RoundTripper {
	return func(next http.RoundTripper) http.RoundTripper {
		return &objectSyncScopeRoundTripper{next: next, namespace: namespace}
	}
}

func (s *objectSyncScopeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, objectSyncAPIBase) {
		return s.next.RoundTrip(req)
	}
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, objectSyncAPIBase), "/")
	global := parts[0] == "objectsyncs"
	namespaced := len(parts) >= 3 && parts[0] == "namespaces" && parts[2] == "objectsyncs"
	if global || (namespaced && parts[1] != s.namespace) {
		klog.ErrorS(nil, "ObjectSync request blocked outside scope", "method", req.Method, "path", req.URL.Path)
		return nil, fmt.Errorf("ObjectSync API request outside namespace %q", s.namespace)
	}
	if namespaced && len(parts) == 3 && req.Method == http.MethodGet {
		watch := req.URL.Query().Get("watch") == "true"
		resp, err := s.next.RoundTrip(req)
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		// Collection request evidence does not contain credentials, query
		// cursors, object names or resource bodies.
		klog.InfoS("Scoped ObjectSync collection request", "path", req.URL.Path, "watch", watch, "status", code)
		return resp, err
	}
	return s.next.RoundTrip(req)
}
