package edge

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeedge/kubeedge/keadm/cmd/keadm/app/cmd/common"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/edgecore/v1alpha1"
)

func TestLegacyEdgeConfigurationReturnsBootstrapFiles(t *testing.T) {
	dir := t.TempDir()
	config := v1alpha1.NewDefaultEdgeCoreConfig()
	ca := filepath.Join(dir, "ca.crt")
	cert := filepath.Join(dir, "client.crt")
	key := filepath.Join(dir, "client.key")
	config.Modules.EdgeHub.TLSCAFile = ca
	config.Modules.EdgeHub.TLSCertFile = cert
	config.Modules.EdgeHub.TLSPrivateKeyFile = key
	config.DataBase.DataSource = filepath.Join(dir, "edgecore.db")
	path := filepath.Join(dir, "edgecore.yaml")
	if err := common.Write2File(path, config); err != nil {
		t.Fatal(err)
	}

	options := newOption()
	options.KubeEdgeVersion = "v1.11.0"
	options.CloudCoreIPPort = "127.0.0.1:10000"
	files, err := createEdgeConfigFiles(options, path)
	if err != nil {
		t.Fatal(err)
	}
	if files != (bootstrapCertificateFiles{ca: ca, cert: cert, key: key}) || files.ready() {
		t.Fatalf("unexpected bootstrap files: %+v", files)
	}
	for _, file := range []string{ca, cert, key} {
		if err := os.WriteFile(file, []byte("test fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !files.ready() {
		t.Fatal("legacy configuration did not detect the generated certificates")
	}
}
