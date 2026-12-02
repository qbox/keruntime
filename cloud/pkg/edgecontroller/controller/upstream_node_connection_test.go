package controller

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	hubcommon "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	hubmodel "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
)

func TestNodeConnectionReportsOrderedPerNode(t *testing.T) {
	// With two FNV-1a shards, these node IDs land on different workers.
	const nodeA, nodeB = "node-a", "node-b"
	type observation struct {
		Node      string `json:"-"`
		Operation string `json:"eventType"`
	}
	observed := make(chan observation, 4)
	releaseOldReport := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOldReport) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := observation{Node: r.Header.Get("NodeName")}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode connection report: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case observed <- got:
		case <-r.Context().Done():
			return
		}
		if got.Node == nodeA && got.Operation == hubmodel.OpDisConnect {
			select {
			case <-releaseOldReport:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(endpoint.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	uc := &UpstreamController{
		config: v1alpha1.EdgeController{ReportNodeConnectionStatusConfig: &v1alpha1.ReportNodeConnectionStatusConfig{
			Schema: endpoint.Scheme, Address: host, Port: uint32(port),
		}},
		httpClient:           server.Client(),
		nodeConnectionShards: newNodeConnectionShards(2, 4),
		configMapLister:      corelisters.NewConfigMapLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)),
		secretLister:         corelisters.NewSecretLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var workers sync.WaitGroup
	for _, shard := range uc.nodeConnectionShards {
		workers.Add(1)
		go func(shard <-chan nodeConnectionEvent) {
			defer workers.Done()
			uc.reportNodeConnectionStatus(ctx, shard)
		}(shard)
	}
	t.Cleanup(func() {
		cancel()
		workers.Wait()
	})
	enqueue := func(nodeID string, connected bool) {
		msg := hubcommon.ConstructConnectMessage(&hubmodel.HubInfo{NodeID: nodeID}, connected)
		uc.enqueueNodeConnectionEvent(ctx, *msg)
	}
	expect := func(nodeID, operation string) {
		t.Helper()
		select {
		case got := <-observed:
			if got.Node != nodeID || got.Operation != operation {
				t.Fatalf("observed report %+v; want %s %s", got, nodeID, operation)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for report %s %s", nodeID, operation)
		}
	}

	enqueue(nodeA, false)
	expect(nodeA, hubmodel.OpDisConnect)
	enqueue(nodeA, true)
	enqueue(nodeB, true)
	enqueue(nodeB, false)
	// The other shard can report while node A's POST waits for a response;
	// node A's reconnect cannot overtake the pending disconnect.
	expect(nodeB, hubmodel.OpConnect)
	expect(nodeB, hubmodel.OpDisConnect)
	release()
	expect(nodeA, hubmodel.OpConnect)
}

type reportRoundTripper func(*http.Request) (*http.Response, error)

func (f reportRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNodeConnectionReportBoundsHTTPRequest(t *testing.T) {
	var sawRequest bool
	uc := &UpstreamController{
		config: v1alpha1.EdgeController{ReportNodeConnectionStatusConfig: &v1alpha1.ReportNodeConnectionStatusConfig{
			Schema: "https", Address: "report.invalid", Port: 443,
		}},
		httpClient: &http.Client{Transport: reportRoundTripper(func(req *http.Request) (*http.Response, error) {
			sawRequest = true
			if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > nodeConnectionReportTimeout {
				t.Errorf("missing or too-long report HTTP deadline: %v", deadline)
			}
			return nil, context.DeadlineExceeded
		})},
	}
	msg := hubcommon.ConstructConnectMessage(&hubmodel.HubInfo{NodeID: "test-node"}, false)
	uc.reportNodeConnectionEvent(context.Background(), nodeConnectionEvent{msg: *msg, nodeID: "test-node"})
	if !sawRequest {
		t.Fatal("status report did not reach HTTP transport")
	}
}
