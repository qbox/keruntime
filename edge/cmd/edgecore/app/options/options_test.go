package options

import (
	"path/filepath"
	"testing"

	"github.com/kubeedge/kubeedge/common/constants"
)

func TestBootstrapFileFlagKeepsDefaultAndAllowsIsolatedFile(t *testing.T) {
	opts := NewEdgeCoreOptions()
	if opts.BootstrapFile != constants.BootstrapFile {
		t.Fatalf("default bootstrap path = %q", opts.BootstrapFile)
	}
	file := filepath.Join(t.TempDir(), "bootstrap-token")
	sets := opts.Flags()
	if err := sets.FlagSet("global").Parse([]string{"--bootstrap-file", file}); err != nil {
		t.Fatal(err)
	}
	if opts.BootstrapFile != file {
		t.Fatalf("bootstrap path = %q, want %q", opts.BootstrapFile, file)
	}
}
