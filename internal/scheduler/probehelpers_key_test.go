package scheduler

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// importPkg imports one more engine build into ph's store.
func importPkg(t *testing.T, ph *probeHost, engine, build string, files map[string][]byte) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: engine, Build: build,
		Platforms: map[string]map[string][]byte{"linux-x86_64": files}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.deps.Engines.(*enginestore.Dir).Import(src); err != nil {
		t.Fatal(err)
	}
}

func keyOf(t *testing.T, ph *probeHost, req script.ProbeRequest) (string, error) {
	t.Helper()
	m := map[string]script.NodeFacts{}
	for _, f := range factsA() {
		m[f.ID] = f
	}
	k, _, err := ph.asyncKey(req, m)
	return k, err
}

// Review S2, decided: a helper may be of another engine build than the
// tool (role() takes any imported build). Its program is looked up in its
// own build only; before, the tool's build was asked first and a program
// it lacks refused the probe.
func TestProbeAsync_HelperOfAnotherEngine(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	importPkg(t, ph, "rpc", "r1", map[string][]byte{"rpc-server": []byte("rpc")})
	req := helperReq("a")
	req.Helpers[0].Engine, req.Helpers[0].Build, req.Helpers[0].Program = "rpc", "r1", "rpc-server"
	if _, err := keyOf(t, ph, req); err != nil {
		t.Fatalf("a helper of another engine build: %v", err)
	}
	req.Helpers[0].Program = "serve" // the tool's build has it; the helper's does not
	if _, err := keyOf(t, ph, req); err == nil || !strings.Contains(err.Error(), "rpc/r1 has no program serve") {
		t.Fatalf("a program of the wrong build: %v", err)
	}
}
