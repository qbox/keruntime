package certsync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
)

func TestNodeSourceIndexMatchesSourceOrderAndRevisionWindow(t *testing.T) {
	const sources = 79 // crosses source blocks and includes an incomplete last leaf
	s := &Snapshot{revision: 4, bySource: make(map[sourceKey]*sourcePlan, sources)}
	for i := 0; i < sources; i++ {
		p := &sourcePlan{
			key:     sourceKey{namespace: fmt.Sprintf("ns-%d", i/30), name: fmt.Sprintf("cert-%02d", i%30)},
			changed: uint64(i/(2*sourceBlockSize) + 1),
		}
		if i%11 == 0 {
			p.changed = s.revision
		}
		if i%2 == 0 {
			p.routes = append(p.routes, route{}, route{Domain: "other"})
		}
		if i%3 == 0 {
			p.routes = append(p.routes, route{NodeScoped: true, NodeName: "node-a"}, route{Domain: "other", NodeScoped: true, NodeName: "node-a"})
		}
		if i%7 == 0 {
			p.routes = append(p.routes, route{NodeScoped: true, NodeName: "node-b"})
		}
		p.routes = append(p.routes, route{NodeScoped: true}) // explicit empty never matches
		s.add(p)
	}
	s.indexRecipients()
	if len(s.directed) != 2 || len(s.broadcast.plans) != (sources+1)/2 || len(s.directed["node-a"].plans) != (sources+2)/3 {
		t.Fatal("recipient index expanded broadcast or duplicated per-source history")
	}
	windows := [][2]uint64{{0, 4}, {0, 1}, {1, 2}, {1, 3}, {3, 4}, {4, 4}, {5, 9}}
	cursors := []SourceID{{}, {Namespace: "ns-0", Name: "cert-17"}, {Namespace: "ns-1", Name: "cert-30"}, {Namespace: "ns-3"}}
	for _, node := range []string{"node-a", "node-b", "unknown-node", ""} {
		for _, window := range windows {
			for _, cursor := range cursors {
				var want, got []SourceID
				after := sourceKey{namespace: cursor.Namespace, name: cursor.Name}
				for _, p := range s.plans {
					if after.less(p.key) && window[0] < p.changed && p.changed <= window[1] {
						for _, r := range p.routes {
							if r.matches(node) {
								want = append(want, p.key.id())
								break
							}
						}
					}
				}
				err := s.VisitNodeSources(node, window[0], window[1], cursor, func(id SourceID) error {
					got = append(got, id)
					return nil
				})
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("node=%q window=%v after=%+v: got %v (%v), want %v", node, window, cursor, got, err, want)
				}
			}
		}
	}
}

func BenchmarkVisitNodeSources(b *testing.B) {
	const sources = 10000
	s := &Snapshot{revision: 2, bySource: make(map[sourceKey]*sourcePlan, sources)}
	for i := 0; i < sources; i++ {
		r := route{NodeScoped: i%2 != 0}
		if r.NodeScoped {
			r.NodeName = fmt.Sprintf("node-%05d", i)
		}
		p := &sourcePlan{key: sourceKey{namespace: "ns", name: fmt.Sprintf("cert-%05d", i)}, routes: []route{r}, changed: 1}
		if i == sources-2 {
			p.changed = 2
		}
		s.add(p)
	}
	s.indexRecipients()
	visit := func(SourceID) error { return nil }
	b.Run("sparse delta", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = s.VisitNodeSources("node-00001", 1, 2, SourceID{}, visit)
		}
	})
	b.Run("sparse delta linear baseline", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			for _, p := range s.plans {
				if p.changed > 1 {
					_ = visit(p.key.id())
				}
			}
		}
	})
}

func TestNodeSourceResumeSkipsSupersededCandidates(t *testing.T) {
	live := []*corev1.Secret{
		certificate("cert-a", "app", "domain", "uid-a", "1"),
		certificate("cert-b", "app", "domain", "uid-b", "1", "node-a"),
		certificate("cert-c", "app", "domain", "uid-c", "1"),
	}
	client := fake.NewSimpleClientset(live[0], live[1], live[2])
	c, store := testController(client, live...)
	first := refresh(t, c)
	stop := errors.New("pause scan")
	var cursor SourceID
	if err := first.VisitNodeSources("node-a", 0, first.Revision(), SourceID{}, func(id SourceID) error {
		cursor = id
		return stop
	}); err != stop || cursor.Name != "cert-a" {
		t.Fatalf("first source = %v, error = %v", cursor, err)
	}
	moved := certificate("cert-b", "app", "domain", "uid-b", "2", "node-b")
	revise(t, client, store, moved)
	latest := refresh(t, c)
	var resumed []string
	if err := latest.VisitNodeSources("node-a", 0, first.Revision(), cursor, func(id SourceID) error {
		resumed = append(resumed, id.Name)
		return nil
	}); err != nil || !reflect.DeepEqual(resumed, []string{"cert-c"}) {
		t.Fatalf("resumed first revision got %v, err %v", resumed, err)
	}
	visit(t, latest, "node-a", first.Revision(), "delete cert-b/app/domain")
	visit(t, latest, "node-b", first.Revision(), "update cert-b/app/domain")
}

func TestTransportLiveBodyPreservesWireFormatAndIsolatesRecipients(t *testing.T) {
	live := certificate("cert", "app", "domain", "uid", "1")
	c, _ := testController(fake.NewSimpleClientset(live), live)
	s := refresh(t, c)
	var wireBodies [][]byte
	for _, node := range []string{"node-a", "node-b"} {
		var count int
		if err := s.DeliverNodeSource(node, stateOf(live).route.source().id(), false, func(msg *beehivemodel.Message) error {
			count++
			if msg.GetResourceVersion() != live.ResourceVersion || msg.GetOperation() != beehivemodel.UpdateOperation {
				t.Fatalf("unexpected live message metadata: %v", msg)
			}
			// Even a caller directly invoking the Marshaler receives no mutable
			// reference to the bytes that will be sent to this or another node.
			body, ok := msg.GetContent().(json.Marshaler)
			if !ok {
				t.Fatal("transport content is not immutable wire JSON")
			}
			mutable, err := body.MarshalJSON()
			if err != nil {
				return err
			}
			mutable[0] = '!'
			encoded, err := json.Marshal(msg)
			if err != nil {
				return err
			}
			var wire struct {
				Body json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(encoded, &wire); err != nil {
				return err
			}
			wireBodies = append(wireBodies, wire.Body)
			msg.FillBody(nil)
			return nil
		}); err != nil || count != 1 {
			t.Fatalf("DeliverNodeSource(%q): sent %d, err %v", node, count, err)
		}
	}
	public := visit(t, s, "node-c", 0, "update cert/app/domain")[0]
	want, err := public.GetContentData()
	if err != nil {
		t.Fatal(err)
	}
	for i, wire := range wireBodies {
		if !bytes.Equal(wire, want) {
			t.Fatalf("recipient %d did not get the same Secret JSON as public Visit", i)
		}
	}
}

func TestTransportDirectedUpdateRequiresNodeBinding(t *testing.T) {
	const node = "node-a"
	retired := certificate("cert", "app", "old", "uid", "1", node)
	client := fake.NewSimpleClientset(retired)
	c, store := testController(client, retired)
	refresh(t, c)
	current := certificate("cert", "app", "current", "uid", "2", node)
	revise(t, client, store, current)
	plan := refresh(t, c)
	source := stateOf(current).route.source().id()

	for _, tc := range []struct {
		node, name string
		bound      bool
		want       []string
		wantErr    error
	}{
		{node, "unbound target receives only the retired key", false, []string{"delete node/node-a/certificates/secret/cert/app/old"}, ErrDirectedUpdateWithheld},
		{node, "bound target receives deletion before live update", true, []string{"delete node/node-a/certificates/secret/cert/app/old", "update node/node-a/certificates/secret/cert/app/current"}, nil},
		{"node-b", "another bound node receives neither", true, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			err := plan.DeliverNodeSource(tc.node, source, tc.bound, func(msg *beehivemodel.Message) error {
				if msg.GetOperation() == beehivemodel.DeleteOperation {
					if body, ok := msg.GetContent().(*corev1.Secret); !ok || len(body.Data) != 0 || body.Kind != "" || body.APIVersion != "" {
						t.Fatal("retired-suffix delete must carry no data or kind when the source still applies")
					}
				}
				got = append(got, msg.GetOperation()+" "+msg.GetResource())
				return nil
			})
			if !errors.Is(err, tc.wantErr) || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("delivery = %v, %v; want %v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}

	// A node may lose readiness after the historical suffix was deleted,
	// even on a bound session. That earlier wire message must not delete
	// the shared namespace/name row.
	held := errors.New("node is NotReady")
	if err := plan.DeliverNodeSource(node, source, true, func(msg *beehivemodel.Message) error {
		if msg.GetOperation() == beehivemodel.UpdateOperation {
			return held
		}
		data, err := msg.GetContentData()
		if err != nil {
			return err
		}
		// MetaServer's SQLite imitator uses this decoder. The legacy
		// store deletes by the message resource and doesn't require kind.
		if _, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, new(unstructured.Unstructured)); !runtime.IsMissingKind(err) {
			t.Fatalf("meta_v2 would accept the old suffix deletion: %v", err)
		}
		return nil
	}); !errors.Is(err, held) {
		t.Fatalf("expected gated update, got %v", err)
	}
}
