package cfgsvc

import (
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// The notes on stored profiles do not read the trained context of a model
// path the path rule refuses; the path note says the load is refused.
func TestStoredNotes_RefusedPathNotRead(t *testing.T) {
	var read []string
	svc, _ := storedEnv(t)
	svc.o.Parse.TrainedCtx = func(p string) (int, bool) { read = append(read, p); return 2048, true }
	notes := svc.StoredNotes(map[string]*config.ProfileSpec{"p": llama("../outside.gguf", 8192), "q": llama("good.gguf", 1024)}, "")
	for _, p := range read {
		if p != "good.gguf" && !hasSuffix(p, "/good.gguf") {
			t.Fatalf("read the trained context of %q", p)
		}
	}
	found := false
	for _, n := range notes {
		if contains(n, `"../outside.gguf"`) && contains(n, "its load is refused") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no note on the refused path: %q", notes)
	}
}

func hasSuffix(s, x string) bool { return len(s) >= len(x) && s[len(s)-len(x):] == x }
func contains(s, x string) bool {
	for i := 0; i+len(x) <= len(s); i++ {
		if s[i:i+len(x)] == x {
			return true
		}
	}
	return false
}
