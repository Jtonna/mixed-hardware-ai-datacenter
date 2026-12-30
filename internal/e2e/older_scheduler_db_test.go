package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// measuringScript is a profile script that uses what R5 adds to scripts,
// as a twin made from the llama package's single.star does: the on_ready
// and on_end reducers, fleet.measured() and plan(log_match=, measure_key=,
// reduce_args=), the last two only when hasattr(fleet, "measured").
const measuringScript = `
    script: |
      def on_ready(lines, need, info):
          return {"lines": len(lines)}
      def on_end(lines, need, info):
          return {"end_lines": len(lines)}
      def plan(req, fleet):
          e = engine("toy")
          n = fleet.node("ps5-a")
          m, kw = {}, {}
          if hasattr(fleet, "measured"):
              m = fleet.measured("older-check", n, e)
              kw = {"log_match": ["."], "measure_key": "older-check", "reduce_args": {"a": 1}}
          r = role(n, e, program = "toy-server",
                   args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
                   needs = mem(device_mib = 4000 + len(m.get("kills", []))))
          return plan([r], api = "chat", ready_timeout_s = 30, **kw)
`

// unguardedScript passes plan(log_match=) without testing for it.
const unguardedScript = `
    script: |
      def plan(req, fleet):
          e = engine("toy")
          r = role(fleet.node("ps5-a"), e, program = "toy-server",
                   args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
                   needs = mem(device_mib = 4000))
          return plan([r], api = "chat", ready_timeout_s = 30, log_match = ["."])
`

// placingScript asks the scheduler's placer as a library twin will:
// fleet.place and fleet.wait only when hasattr(fleet, "place"), else the
// node by name, so an older scheduler serves it too.
const placingScript = `
    script: |
      def plan(req, fleet):
          e = engine("toy")
          n = fleet.node("ps5-a")
          if hasattr(fleet, "place"):
              p = fleet.place(4000, nodes = [n])
              if not p.ok:
                  fleet.wait(p.message)
              n = p.nodes[0].node
          r = role(n, e, program = "toy-server",
                   args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
                   needs = mem(device_mib = 4000))
          return plan([r], api = "chat", ready_timeout_s = 30)
`

// unguardedPlacingScript calls fleet.place and fleet.wait without testing
// for them: an older scheduler refuses this profile alone.
const unguardedPlacingScript = `
    script: |
      def plan(req, fleet):
          e = engine("toy")
          p = fleet.place(4000, nodes = ["ps5-a"])
          if not p.ok:
              fleet.wait(p.message)
          r = role(p.nodes[0].node, e, program = "toy-server",
                   args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
                   needs = mem(device_mib = 4000))
          return plan([r], api = "chat", ready_timeout_s = 30)
`

// refusedForPlace: the answer is a scheduler's refusal of a script because
// its fleet has no place, not some other failure that mentions the word.
func refusedForPlace(status int, body string) bool {
	return status == 503 && strings.Contains(body, "script refused") && strings.Contains(body, "struct has no .place attribute")
}

func TestRefusedForPlaceTakesNoOtherFailure(t *testing.T) {
	const refusal = `{"error":{"code":503,"message":"script refused: profile toy-placing-unguarded: the script failed (runtime): profile.star:3:12: plan: struct has no .place attribute","reason":"script refused"}}`
	if !refusedForPlace(503, refusal) {
		t.Error("the refusal is not taken")
	}
	for body, status := range map[string]int{
		refusal: 500,
		`{"error":{"code":503,"message":"load failed: the placement on ps5-a did not become ready","reason":"load_failed"}}`:                          503,
		`{"error":{"code":503,"message":"script refused: profile toy-placing-unguarded: fleet.place: no placement facts","reason":"script refused"}}`: 503,
	} {
		if refusedForPlace(status, body) {
			t.Errorf("%d %s is taken as the refusal", status, body)
		}
	}
}

// importLlamaB1 imports the llama build b1 the clusters of this file run
// (two fake programs and the package's library) into the store.
func importLlamaB1(t *testing.T, store string, lib []byte) enginestore.Ref {
	t.Helper()
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {"llama-server": []byte("a program"), "rpc-server": []byte("a program")}},
		Lib:       map[string][]byte{"llama.star": lib}}); err != nil {
		t.Fatal(err)
	}
	ref, err := enginestore.Open(store).Import(src)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// llamaB1Figures is the figures_digests option twin make records for that
// build: its programs' digest on the one platform.
func llamaB1Figures(t *testing.T) string {
	t.Helper()
	store := t.TempDir()
	ref := importLlamaB1(t, store, []byte("# any library: the digest is the programs'\n"))
	p, ok := enginestore.Open(store).Get(ref)
	if !ok {
		t.Fatal("llama b1 not in the store")
	}
	d, ok := enginestore.PlatformDigest(p, scriptPlatform)
	if !ok {
		t.Fatal("llama b1 has no programs on " + scriptPlatform)
	}
	return scriptPlatform + "=files:" + d
}

// singleTwin is a twin made from the llama package's profiles/single.star,
// as this build ships it.
func singleTwin(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(moduleRoot(), "examples", "engines", "llama", "profiles", "single.star"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("  twin:\n    kind: script\n    options:\n      model: twin.gguf\n      ctx: \"4096\"\n      build: b1\n" +
		"      node: ps5-a\n      device_mib: \"3000\"\n      ready_timeout_s: \"60\"\n" +
		"      figures_build: b1\n      figures_digests: \"" + llamaB1Figures(t) + "\"\n    script: |\n")
	for _, l := range strings.Split(strings.TrimRight(string(src), "\n"), "\n") {
		if l == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("      " + l + "\n")
	}
	return b.String()
}

// TestOlderSchedulerServesOnNewSchedulerDB: going back from this build to the
// previous scheduler (an llm-scheduler built from the last release's code,
// in POTLUCK_OLDER_SCHEDULER; scripts/scheduler-db-older-check.sh builds it
// from a git ref).
//
//  1. This build serves a measuring script profile, so scheduler.db holds
//     script_measurements and script_measure_migrations with a row, and the
//     stored configuration holds the measuring scripts.
//  2. The older scheduler starts on that file and that configuration (no
//     import) and serves: a plain script, a twin made from this build's
//     single.star, and a measuring script that tests hasattr(fleet,
//     "measured") as single.star does. A script that
//     passes plan(log_match=) without testing gets a clean 503 naming the
//     keyword, and the scheduler stays healthy. The same for fleet.place
//     and fleet.wait: a script that tests hasattr(fleet, "place") is
//     served, one that calls them without testing is refused alone.
//  3. This build reads its rows back: all it wrote, and any the older
//     scheduler added only for the profiles it served.
//
// A migration of this build that the older code cannot live with (a table
// or ledger it owns changed, a newer version of its own ledger), or a new
// global a stored script names (the older one refuses the whole stored
// configuration and serves nothing), fails it.
func TestOlderSchedulerServesOnNewSchedulerDB(t *testing.T) {
	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		t.Skip("POTLUCK_OLDER_SCHEDULER is not set: run scripts/scheduler-db-older-check.sh")
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nodes := []map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}
	plain := "  toy-plain:\n    kind: script\n" + toyScript("ps5-a", "chat", 4000)
	measuring := "  toy-r5:\n    kind: script\n" + measuringScript +
		"  toy-unguarded:\n    kind: script\n" + unguardedScript + singleTwin(t) +
		"  toy-placing:\n    kind: script\n" + placingScript +
		"  toy-placing-unguarded:\n    kind: script\n" + unguardedPlacingScript
	// one node: each profile is unloaded before the next is asked for
	chat := func(c *scriptCluster, model string) (int, string) {
		for _, r := range c.running() {
			c.post("/api/unload", fmt.Sprintf(`{"model":%q}`, r.Model))
		}
		c.waitFor("the node free", 20*time.Second, func() bool { return len(c.running()) == 0 })
		return c.post("/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
	}

	// 1. this build writes a measurement row
	c := startScriptClusterIn(t, plain+measuring, nodes, dataDir, false)
	if status, body := chat(c, "toy-r5"); status != 200 {
		t.Fatalf("this build did not serve the measuring profile: %d %s", status, body)
	}
	if status, body := chat(c, "twin"); status != 200 {
		t.Fatalf("this build did not serve the single.star twin: %d %s", status, body)
	}
	for _, m := range []string{"toy-placing", "toy-placing-unguarded"} {
		if status, body := chat(c, m); status != 200 {
			t.Fatalf("this build did not serve %s (fleet.place): %d %s", m, status, body)
		}
	}
	rowsOf := func(c *scriptCluster, key string) int {
		_, b := c.get("/api/measurements?key=" + key)
		var doc struct {
			Measurements []map[string]any `json:"measurements"`
		}
		if json.Unmarshal([]byte(b), &doc) != nil {
			return -1
		}
		return len(doc.Measurements)
	}
	c.waitFor("this build's measurement rows", 15*time.Second, func() bool {
		_, b := c.get("/api/measurements")
		return rowsOf(c, "older-check") == 1 && strings.Contains(b, `"key":"llama/twin.gguf/c4096/`)
	})
	stopCluster(t, c.cluster)
	wrote := storedRows(t, dataDir, "this build's measurement store")

	// 2. the older scheduler starts on the file and serves
	saved := schedBin
	schedBin = older
	oc := startScriptClusterIn(t, plain+measuring, nodes, dataDir, true) // on the configuration this build stored
	schedBin = saved
	if status, body := chat(oc, "toy-plain"); status != 200 {
		t.Fatalf("the older scheduler did not serve on this build's scheduler.db: %d %s", status, body)
	}
	if status, body := chat(oc, "twin"); status != 200 {
		t.Fatalf("the older scheduler did not serve the single.star twin: %d %s", status, body)
	}
	if status, body := chat(oc, "toy-r5"); status != 200 {
		t.Fatalf("the older scheduler did not serve the measuring script that tests for fleet.measured: %d %s", status, body)
	}
	status, body := chat(oc, "toy-unguarded")
	if status != 503 || !strings.Contains(body, "log_match") {
		t.Fatalf("the older scheduler's answer to a script passing plan(log_match=): %d %s; want a 503 that names log_match", status, body)
	}
	refusal := body
	if status, body := chat(oc, "toy-placing"); status != 200 {
		t.Fatalf("the older scheduler did not serve the script that tests for fleet.place: %d %s", status, body)
	}
	// an older build with fleet.place serves it; one without refuses it alone
	if status, body := chat(oc, "toy-placing-unguarded"); status != 200 && !refusedForPlace(status, body) {
		t.Fatalf("the older scheduler's answer to a script calling fleet.place without testing: %d %s; want 200, or a 503 because fleet has no place", status, body)
	}
	if status, body := oc.get("/api/health"); status != 200 {
		t.Fatalf("the older scheduler is not healthy after the fleet.place refusal: %d %s", status, body)
	}
	if status, body := oc.get("/api/health"); status != 200 {
		t.Fatalf("the older scheduler is not healthy after the refusal: %d %s", status, body)
	}
	stopCluster(t, oc.cluster)

	// 3. this build reads its rows back: every row it wrote, and any row
	// the older scheduler added only for a profile it served (an older
	// build with the measure store, R5 or newer, records its own loads;
	// one before it adds none)
	after := storedRows(t, dataDir, "this build's measurement store after the older scheduler")
	for id := range wrote {
		if _, ok := after[id]; !ok {
			t.Errorf("row %s, written by this build, is gone after the older scheduler (rows now: %v)", id, after)
		}
	}
	served := map[string]bool{"toy-plain": true, "twin": true, "toy-r5": true, "toy-placing": true, "toy-placing-unguarded": true}
	for id, profile := range after {
		if _, ok := wrote[id]; !ok && !served[profile] {
			t.Errorf("row %s appeared after the older scheduler for profile %q, which it did not serve", id, profile)
		}
	}
	t.Logf("older scheduler %s: started on this build's scheduler.db, served toy-plain, the single.star twin and toy-r5, refused toy-unguarded (%s); this build read its rows back",
		older, strings.TrimSpace(refusal))
}

// storedRows reads the measurement store in dataDir as this build does:
// every row's ID and the profile that measured it last. A row it cannot
// read, or a store it cannot open, fails the test.
func storedRows(t *testing.T, dataDir, what string) map[string]string {
	t.Helper()
	st, err := bench.OpenShared(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ms, err := measure.Open(st)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	rows, skipped, err := ms.All()
	if err != nil || len(skipped) != 0 || len(rows) == 0 {
		t.Fatalf("%s: rows %+v skipped %v err %v", what, rows, skipped, err)
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.ID.String()] = r.Profile
	}
	return out
}

// startScriptClusterIn is startScriptCluster with the scheduler's data
// directory given, so two schedulers can run on one file in turn.
func startScriptClusterIn(t *testing.T, profiles string, nodes []map[string]any, dataDir string, keepConfig bool) *scriptCluster {
	t.Helper()
	store := engineStore(t) // toy b1
	lib, err := os.ReadFile(filepath.Join(moduleRoot(), "examples", "engines", "llama", "lib", "llama.star"))
	if err != nil {
		t.Fatal(err)
	}
	importLlamaB1(t, store, lib)
	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	c := startCluster(t, options{
		defaults: "  membership: agents\n",
		topLevel: "data_dir: \"" + filepath.ToSlash(dataDir) + "\"\n",
		args:     []string{"--programs-dir", programs},
		env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
			"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": store},
		profiles:   profiles,
		ggufModels: true,
		keepConfig: keepConfig,
	})
	sc := &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}
	sc.startFakeAgents(nodes)
	return sc
}

// stopCluster stops c's scheduler as the cluster's cleanup does, so it
// closes its database before another scheduler opens it.
func stopCluster(t *testing.T, c *cluster) {
	t.Helper()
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
