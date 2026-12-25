package client

import (
	"fmt"
	"net/http"
	"strings"

	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

const objectSyncAPIBase = "/apis/reliablesyncs.kubeedge.io/v1alpha1/"

type objectSyncPointRoundTripper struct{ next http.RoundTripper }

func objectSyncPointTransport(next http.RoundTripper) http.RoundTripper {
	return objectSyncPointRoundTripper{next: next}
}

func (s objectSyncPointRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if (req.Method == http.MethodGet || req.Method == http.MethodDelete) && strings.HasPrefix(req.URL.Path, objectSyncAPIBase) {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, objectSyncAPIBase), "/"), "/")
		collection := len(parts) == 1 && (parts[0] == "objectsyncs" || parts[0] == "clusterobjectsyncs") ||
			len(parts) == 3 && parts[0] == "namespaces" && parts[2] == "objectsyncs"
		if collection {
			monitor.ObjectSyncCollectionBlocked.Inc()
			klog.ErrorS(nil, "ObjectSync collection request blocked in on-demand mode", "method", req.Method, "path", req.URL.Path)
			return nil, fmt.Errorf("reliable checkpoint collection requests are disabled in on-demand mode")
		}
	}
	return s.next.RoundTrip(req)
}

type objectSyncScopeRoundTripper struct {
	next       http.RoundTripper
	namespaces map[string]bool
}

func objectSyncScopeTransport(namespace string, additional ...string) func(http.RoundTripper) http.RoundTripper {
	allowed := map[string]bool{namespace: true}
	for _, ns := range additional {
		if ns != "" {
			allowed[ns] = true
		}
	}
	return func(next http.RoundTripper) http.RoundTripper {
		return &objectSyncScopeRoundTripper{next: next, namespaces: allowed}
	}
}

func (s *objectSyncScopeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, objectSyncAPIBase) {
		return s.next.RoundTrip(req)
	}
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, objectSyncAPIBase), "/")
	global := parts[0] == "objectsyncs"
	namespaced := len(parts) >= 3 && parts[0] == "namespaces" && parts[2] == "objectsyncs"
	if global || (namespaced && !s.namespaces[parts[1]]) {
		klog.ErrorS(nil, "ObjectSync request blocked outside scope", "method", req.Method, "path", req.URL.Path)
		return nil, fmt.Errorf("ObjectSync API request outside configured namespace scope")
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
