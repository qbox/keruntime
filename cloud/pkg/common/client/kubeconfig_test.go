package client

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
)

func TestBuildKubeEdgeConfigHonorsKubeconfigEnvironment(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	dir := t.TempDir()
	write := func(name, endpoint string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		data := "apiVersion: v1\nkind: Config\n" +
			"clusters:\n- name: example\n  cluster:\n    server: " + endpoint + "\n" +
			"contexts:\n- name: example\n  context:\n    cluster: example\n    user: example\n" +
			"current-context: example\nusers:\n- name: example\n  user: {}\n"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	envConfig := write("env.yaml", "https://192.0.2.1")
	explicit := write("explicit.yaml", "https://192.0.2.2")
	t.Setenv(clientcmd.RecommendedConfigPathEnvVar, envConfig)

	for _, tc := range []struct{ path, want string }{
		{"", "https://192.0.2.1"},
		{explicit, "https://192.0.2.2"},
	} {
		config, err := BuildKubeEdgeConfig("", tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if config.Host != tc.want {
			t.Fatalf("server = %q, want %q", config.Host, tc.want)
		}
	}
}
