package v1alpha1

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadNodeIDTrimsFileLineEnding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node-id")
	if err := os.WriteFile(path, []byte("cloud-ci\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := NewDefaultCloudCoreConfig()
	cfg.Modules.CloudIdentity.IDType = 2
	if err := cfg.ReadNodeID(path); err != nil {
		t.Fatal(err)
	}
	if cfg.CloudCoreNodeID != "cloud-ci" || cfg.Modules.CloudIdentity.ID != "cloud-ci" {
		t.Fatalf("read node ID %q, cloud identity %q", cfg.CloudCoreNodeID, cfg.Modules.CloudIdentity.ID)
	}
	if err := os.WriteFile(path, []byte(" \n\t"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ReadNodeID(path); err == nil {
		t.Fatal("an empty node ID file was accepted")
	}
}
