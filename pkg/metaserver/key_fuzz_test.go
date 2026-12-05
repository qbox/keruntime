//go:build go1.18
// +build go1.18

package metaserver

import (
	"strings"
	"testing"
)

func FuzzParseKey(f *testing.F) {
	f.Add("/core/v1/pods/default/edge")
	f.Add("/apps/v1/deployments/")
	f.Add("////")
	f.Fuzz(func(t *testing.T, key string) {
		if len(key) > 4096 {
			return
		}
		gvr, namespace, name := ParseKey(key)
		for _, part := range []string{gvr.Group, gvr.Version, gvr.Resource, namespace, name} {
			if strings.Contains(part, "/") {
				t.Fatalf("parsed key component contains the path delimiter: %q", part)
			}
		}
	})
}
