package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval: going back after
// this build removed an engine's last build. This build removes gone/g1,
// the only build of engine gone, through the API (the engine leaves the
// store); the store's .active.json also gets a key for a build that is
// neither listed nor on disk, as a crash or a failed write mid-removal
// leaves it. The previous scheduler (POTLUCK_OLDER_SCHEDULER; built from a
// git ref by scripts/engines-older-check.sh) then starts on that store:
// it lists the other engine with its active build and no problems, does
// not list the removed engine, serves a request, and imports and
// activates the removed engine again.
func TestOlderSchedulerServesOnAStoreAfterALastBuildRemoval(t *testing.T) {
	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		t.Skip("POTLUCK_OLDER_SCHEDULER is not set: run scripts/engines-older-check.sh")
	}
	store := t.TempDir()
	pkg := func(engine, build string) string {
		dir := t.TempDir()
		if err := enginepkg.Write(dir, enginepkg.Spec{Engine: engine, Build: build,
			Platforms: map[string]map[string][]byte{scriptPlatform: {"server": []byte(engine + build)}}}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for _, e := range []string{"gone", "keep"} {
		if _, err := enginestore.Open(store).Import(pkg(e, e[:1]+"1")); err != nil {
			t.Fatal(err)
		}
	}
	start := func(bin string) *cluster {
		saved := schedBin
		schedBin = bin
		defer func() { schedBin = saved }()
		o := options{profiles: profilesCommand, env: map[string]string{"LLM_SCHEDULER_ENGINES_DIR": store}}
		o.members = append(o.members, smallNode(psA, "pod-a", "192.0.2.2"))
		return startCluster(t, o)
	}
	stop := func(c *cluster) {
		if err := interrupt(c.cmd); err != nil {
			killTree(c.cmd)
		}
		select {
		case <-c.done:
		case <-time.After(15 * time.Second):
			killTree(c.cmd)
			<-c.done
		}
	}

	// 1. this build removes the engine's last build
	c := start(schedBin)
	if code, out := c.engineCLI("rm", "gone", "g1"); code != 0 || !strings.Contains(out, "the engine is no longer in the store") {
		t.Fatalf("this build's rm of gone/g1: %d %s", code, out)
	}
	stop(c)
	af := filepath.Join(store, ".active.json")
	b, err := os.ReadFile(af)
	if err != nil || strings.Contains(string(b), `"gone"`) || !strings.Contains(string(b), `"keep"`) {
		t.Fatalf(".active.json after the removal: %s %v", b, err)
	}
	var doc map[string]map[string]string
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	doc["active"]["ghost"] = "x1" // a removal that stopped before the write
	b, _ = json.Marshal(doc)
	os.WriteFile(af, b, 0o644)

	// 2. the previous scheduler on that store
	c = start(older)
	if active, builds, problems := c.engineBuildsOf("keep"); active != "k1" || len(builds["k1"]) != 1 || len(problems) != 0 {
		t.Fatalf("the older scheduler: keep active %q builds %v problems %v", active, builds, problems)
	}
	if _, builds, _ := c.engineBuildsOf("gone"); len(builds) != 0 {
		t.Fatalf("the older scheduler lists the removed engine: %v", builds)
	}
	if status, body := c.chat("tiny:2k", true); status != 200 {
		t.Fatalf("the older scheduler did not serve: %d %s", status, body)
	}
	var arc bytes.Buffer
	if _, err := enginestore.Pack(pkg("gone", "g1"), &arc, enginestore.PackOptions{Gzip: true}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(c.url+"/api/engines/import", "application/gzip", &arc)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("the older scheduler's import of gone/g1: %d", resp.StatusCode)
	}
	if status, body := c.post("/api/engines/gone/active", `{"build":"g1"}`); status != 200 {
		t.Fatalf("the older scheduler's activate of gone/g1: %d %s", status, body)
	}
	if active, _, _ := c.engineBuildsOf("gone"); active != "g1" {
		t.Fatalf("gone after the older scheduler's import: active %q", active)
	}
	t.Logf("older scheduler %s: listed keep/k1 active with no problems, not the removed engine, served, imported and activated gone/g1 again", older)
}
