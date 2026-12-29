package llama_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Since #49 any use of the built-in engine other than a direct call with
// a literal name (an alias, an argument, a computed name) counts as a use
// of every engine and refuses removals: the package's library and
// profiles never use it that way.
func TestPackageScriptsNameTheirEnginesDirectly(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("lib", "*.star"))
	more, _ := filepath.Glob(filepath.Join("profiles", "*.star"))
	files = append(files, more...)
	if len(files) < 3 {
		t.Fatalf("found %v", files)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		ms, err := script.EngineMentions(string(src))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, m := range ms {
			if m.Computed || (m.Engine != "llama" && m.Engine != "") {
				t.Errorf("%s:%d: %s (engine %q, computed %v)", f, m.Line, m.Call, m.Engine, m.Computed)
			}
		}
	}
}
