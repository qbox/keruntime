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

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
	hubcommon "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	hubmodel "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
)

func TestNodeConnectionReportsOrderedPerNode(t *testing.T) {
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
		httpClient:            server.Client(),
		nodeConnectionReports: newNodeConnectionQueue(4),
		configMapLister:       corelisters.NewConfigMapLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)),
		secretLister:          corelisters.NewSecretLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			uc.nodeConnectionReports.run(ctx, uc.reportNodeConnectionEvent)
		}()
	}
	t.Cleanup(func() {
		cancel()
		uc.nodeConnectionReports.keys.ShutDown()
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
	// The other worker can report while node A's POST waits for a response;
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

func TestNodeConnectionQueueDoesNotBlockOnBacklog(t *testing.T) {
	q := newNodeConnectionQueue(2)
	add := func(node string, connected bool) {
		msg := hubcommon.ConstructConnectMessage(&hubmodel.HubInfo{NodeID: node}, connected)
		q.add(nodeConnectionEvent{msg: *msg, nodeID: node})
	}
	add("slow", false)
	first, _ := q.keys.Get() // Simulate a worker stalled with this node in flight.
	if got := q.next(first.(string)); got.msg.GetOperation() != hubmodel.OpDisConnect {
		t.Fatal("first report was not the disconnect")
	}
	for i := 0; i < 1000; i++ {
		add("slow", false)
		add("slow", true)
	}
	add("other", true)
	if q.size != 2 || len(q.pending["slow"].events) != 1 {
		t.Fatalf("expected bounded backlog and room for a different node, pending=%d", q.size)
	}
	if q.keys.Len() != 1 {
		t.Fatal("work queue dispatched the busy node twice or blocked the other node")
	}
	other, _ := q.keys.Get()
	otherEvent := q.next(other.(string))
	if other != "other" || otherEvent.msg.GetOperation() != hubmodel.OpConnect {
		t.Fatal("different node could not progress independently")
	}
	q.keys.Done(other)
	q.keys.Done(first)
	if q.keys.Len() != 1 {
		t.Fatal("lost the pending node report")
	}
	key, _ := q.keys.Get()
	event := q.next(key.(string))
	if got := event.msg.GetOperation(); got != hubmodel.OpConnect {
		t.Fatalf("got %s; want the latest connect after coalescing", got)
	}
	q.keys.Done(key)
	if q.size != 0 || q.keys.Len() != 0 {
		t.Fatal("did not drain report queue")
	}
}

type snapshotMessageSink struct {
	messagelayer.MessageLayer
	sent chan model.Message
}

func (s snapshotMessageSink) Send(msg model.Message) error {
	s.sent <- msg
	return nil
}

func TestNodeConnectionReportFailureDoesNotSkipLegacySnapshot(t *testing.T) {
	const node = "edge"
	configMaps := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	cm := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "cm"}}
	secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "secret"}}
	if err := configMaps.Add(cm); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Add(secret); err != nil {
		t.Fatal(err)
	}
	sent := make(chan model.Message, 2)
	uc := &UpstreamController{
		config: v1alpha1.EdgeController{ReportNodeConnectionStatusConfig: &v1alpha1.ReportNodeConnectionStatusConfig{
			Schema: "https", Address: "report.invalid", Port: 443,
		}},
		httpClient: &http.Client{Transport: reportRoundTripper(func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})},
		configMapLister: corelisters.NewConfigMapLister(configMaps),
		secretLister:    corelisters.NewSecretLister(secrets),
		messageLayer:    snapshotMessageSink{sent: sent},
	}
	msg := hubcommon.ConstructConnectMessage(&hubmodel.HubInfo{NodeID: node}, true)
	uc.reportNodeConnectionEvent(context.Background(), nodeConnectionEvent{msg: *msg, nodeID: node})
	got := make(map[interface{}]bool)
	timeout := time.After(time.Second)
	for i := 0; i < 2; i++ {
		select {
		case msg := <-sent:
			got[msg.GetContent()] = true
		case <-timeout:
			t.Fatal("HTTP failure skipped legacy snapshot")
		}
	}
	if !got[cm] || !got[secret] {
		t.Fatalf("missing ConfigMap or Secret in legacy snapshot: %v", got)
	}
}
