package certsync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestBulkConfirmationUsesNativeDataAndExactMetadata(t *testing.T) {
	const replacementName = "historical-000"
	live := certificate("live", "app", "domain", "uid", "4")
	for _, mismatchedResponse := range []string{"", "wrong version", "full object"} {
		name := mismatchedResponse
		if name == "" {
			name = "paged metadata"
		}
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/certificates/secrets" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				params := r.URL.Query()
				if params.Get("limit") != strconv.Itoa(secretPageSize) {
					t.Errorf("unbounded Secret list: %s", r.URL)
				}
				selector, next := params.Get("labelSelector"), params.Get("continue")
				mu.Lock()
				requests = append(requests, selector+"/"+next)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				var result interface{}
				switch selector {
				case nativeSecrets:
					if strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadataList") || params.Has("resourceVersion") {
						t.Errorf("expected latest full native data, got Accept=%s and %s", r.Header.Get("Accept"), r.URL)
					}
					page := &corev1.SecretList{
						TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"},
						ListMeta: metav1.ListMeta{ResourceVersion: "1234"},
					}
					if next == "" {
						page.Continue = "native-page-2"
					} else {
						page.Items = []corev1.Secret{*live}
					}
					result = page
				case nonNativeSecrets:
					if got := r.Header.Get("Accept"); got != "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1" {
						t.Errorf("expected metadata-only negotiation, got %s", got)
					}
					meta := &metav1.PartialObjectMetadataList{
						TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"},
						ListMeta: metav1.ListMeta{ResourceVersion: "1234"},
					}
					if next == "" {
						if params.Get("resourceVersion") != "1234" || params.Get("resourceVersionMatch") != "Exact" {
							t.Errorf("metadata was not read at the native list's exact revision: %s", r.URL)
						}
						meta.Continue = "metadata-page-2"
					} else {
						if params.Has("resourceVersion") || params.Has("resourceVersionMatch") {
							t.Errorf("metadata continue token combined with resourceVersion options: %s", r.URL)
						}
						meta.Items = []metav1.PartialObjectMetadata{{ObjectMeta: metav1.ObjectMeta{
							Namespace: live.Namespace, Name: replacementName, UID: "new-owner", ResourceVersion: "9",
						}}}
					}
					switch mismatchedResponse {
					case "wrong version":
						meta.ResourceVersion = "1235"
					case "full object":
						meta.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}
					}
					result = meta
				default:
					t.Errorf("unexpected or missing label selector: %q", selector)
					http.NotFound(w, r)
					return
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			c := &Controller{client: client}
			inputs := []*sourceInput{{key: sourceKey{namespace: live.Namespace, name: live.Name}}}
			for i := 0; i < 4*bulkConfirmation; i++ {
				inputs = append(inputs, &sourceInput{key: sourceKey{namespace: live.Namespace, name: fmt.Sprintf("historical-%03d", i)}})
			}
			err = c.confirmNamespace(context.Background(), live.Namespace, inputs, true)
			wantRequests := []string{nativeSecrets + "/", nativeSecrets + "/native-page-2", nonNativeSecrets + "/"}
			if mismatchedResponse != "" {
				if err == nil {
					t.Fatal("mis-negotiated or stale metadata accepted")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				wantRequests = append(wantRequests, nonNativeSecrets+"/metadata-page-2")
				if !inputs[0].state.managed || inputs[0].live == "" {
					t.Fatal("native live source not confirmed")
				}
				if got, want := inputs[1].state, (sourceState{exists: true, uid: "new-owner", version: "9"}); got != want || inputs[1].live != "" {
					t.Fatalf("unmanaged replacement state = %+v, want %+v", got, want)
				}
				for _, missing := range inputs[2:] {
					if missing.state.exists || missing.live != "" {
						t.Errorf("expected absent source: %v", missing.key)
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(requests, wantRequests) {
				t.Errorf("requests = %v, want %v; must not issue historical GETs", requests, wantRequests)
			}
		})
	}
}
