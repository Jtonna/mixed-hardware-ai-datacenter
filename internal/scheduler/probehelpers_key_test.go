package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// Review S1: the key covers every file of the helper's engine set (a
// shared library beside the program, replaced by a re-import under the same
// build name, changes the answer) and every shard of a split model named by
// {file:}, not only the shard named.
func TestProbeAsync_KeyCoversTheEngineSetAndTheShards(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	importPkg(t, ph, "rpc", "r1", map[string][]byte{"rpc-server": []byte("rpc"), "libggml.so": []byte("lib one")})
	req := helperReq("a")
	req.Helpers[0].Engine, req.Helpers[0].Build, req.Helpers[0].Program = "rpc", "r1", "rpc-server"
	k1, err := keyOf(t, ph, req)
	if err != nil {
		t.Fatal(err)
	}
	// a build whose program is the same but whose library beside it is not
	// (as a re-import under the same build name would be)
	importPkg(t, ph, "rpc", "r2", map[string][]byte{"rpc-server": []byte("rpc"), "libggml.so": []byte("lib two")})
	req.Helpers[0].Build = "r2"
	if k2, err := keyOf(t, ph, req); err != nil || k2 == k1 {
		t.Fatalf("another library in the helper's set gives the same key (%v)", err)
	}

	// a split model: the second shard replaced
	models := t.TempDir()
	for _, n := range []string{"m-00001-of-00002.gguf", "m-00002-of-00002.gguf"} {
		os.WriteFile(filepath.Join(models, n), []byte("shard"), 0o644)
	}
	ph.deps.FilePath = func(rel string) (string, bool) {
		p := filepath.Join(models, rel)
		_, err := os.Stat(p)
		return p, err == nil
	}
	r := helperReq("a")
	r.Args = append(r.Args, "-m", "{file:m-00001-of-00002.gguf}")
	s1, err := keyOf(t, ph, r)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	p2 := filepath.Join(models, "m-00002-of-00002.gguf")
	os.WriteFile(p2, []byte("other shard"), 0o644)
	os.Chtimes(p2, later, later)
	if s2, _ := keyOf(t, ph, r); s2 == s1 {
		t.Fatal("a replaced second shard gives the same key")
	}
}
