package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// Engine packages imported while Potluck runs, end to end: the real
// llm-scheduler and potluck-fake-agents --run-programs. The llm-scheduler
// engine commands pack a folder holding the toy engine's real program and
// import it through the API while another script instance serves (it keeps
// serving); the build is activated, a script profile created through the
// API, and a fake node fetches the set and serves a chat with it. A second
// platform is merged into the build; removing a build is refused while an
// instance uses it and allowed after the unload; after a scheduler restart
// the packages are back, trusted by their stamps.

// engineCLI runs `llm-scheduler engine args...` against the cluster.
func (c *cluster) engineCLI(args ...string) (int, string) {
	c.t.Helper()
	cmd := exec.Command(schedBin, append([]string{"engine"}, args...)...)
	cmd.Env = append(os.Environ(), "LLM_SCHEDULER_URL="+c.url)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		c.t.Fatalf("engine %v: %v", args, err)
	}
	return code, string(out)
}

// restart stops the scheduler cleanly and starts it again with the same
// flags and environment (its cleanup then stops the new process).
func (c *cluster) restart() {
	c.t.Helper()
	old := c.cmd
	if err := interrupt(old); err != nil {
		c.t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-time.After(30 * time.Second):
		c.t.Fatal("the scheduler did not stop")
	}
	cmd := exec.Command(old.Path, old.Args[1:]...)
	cmd.Env, cmd.Stderr = old.Env, c.stderr
	prepareCmd(cmd)
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	done := make(chan struct{})
	c.cmd, c.done = cmd, done
	go func() { c.exitErr = cmd.Wait(); close(done) }()
	harness.WaitForOK(c.t, c.url+"/health", 15*time.Second)
}

func (c *cluster) runningEntryOf(model string) map[string]any {
	doc := c.jsonGet("/running")
	for _, r := range doc["running"].([]any) {
		if e := r.(map[string]any); e["model"] == model {
			return e
		}
	}
	return nil
}

// engineBuildsOf is GET /api/engines for one engine: active build and the
// platforms of each build.
func (c *cluster) engineBuildsOf(engine string) (string, map[string][]string, []any) {
	m := c.jsonGet("/api/engines")
	out := map[string][]string{}
	active := ""
	for _, e := range m["engines"].([]any) {
		ev := e.(map[string]any)
		if ev["engine"] != engine {
			continue
		}
		active, _ = ev["active"].(string)
		for _, b := range ev["builds"].([]any) {
			bv := b.(map[string]any)
			var plats []string
			for _, p := range bv["platforms"].([]any) {
				plats = append(plats, p.(string))
			}
			out[bv["build"].(string)] = plats
		}
	}
	return active, out, m["problems"].([]any)
}

func chatScript(engineCall, node string) string {
	return fmt.Sprintf(`def plan(req, fleet):
    e = %s
    r = role(fleet.node(%q), e, program = %q,
             args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 2000))
    return plan([r], api = "chat", ready_timeout_s = 30)
`, engineCall, node, toyProgram())
}

// engineCluster is a running llm-scheduler with an engine store holding
// toy/b1, two fake nodes (ps5-a, ps5-b) that fetch and run engine sets, and
// toy-chat serving on ps5-a.
type engineCluster struct {
	c            *cluster
	sc           *splitCluster
	store, cache string
	prog         []byte // the toy engine's program
	before       map[string]any
}

func startEngineCluster(t *testing.T) *engineCluster {
	prog := buildToyEngine(t)
	// the store starts with toy/b1 (its first build: active)
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {toyProgram(): prog}}}); err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	if _, err := enginestore.Open(store).Import(src); err != nil {
		t.Fatal(err)
	}
	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	indent := func(s string) string {
		return "      " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n      ") + "\n"
	}
	c := startCluster(t, options{
		defaults: "  membership: agents\n",
		args:     []string{"--programs-dir", programs},
		env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
			"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": store},
		profiles: "  toy-chat:\n    kind: script\n    script: |\n" + indent(chatScript(`engine("toy")`, "ps5-a")),
	})
	cache := t.TempDir()
	sc := &splitCluster{scriptCluster: &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}, agentsOut: &syncBuf{}}
	nodes := []map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000), node("02:00:00:00:00:02", "ps5-b", 14000)}
	nf := filepath.Join(t.TempDir(), "nodes.json")
	nb, _ := json.Marshal(map[string]any{"nodes": nodes})
	os.WriteFile(nf, nb, 0o644)
	ep := freeLoopbackPort(t)
	agents := exec.Command(buildFakeAgents(t), "--scheduler", c.url, "--nodes", nf, "--addr-base", "127.0.0.2",
		"--agent-port", strconv.Itoa(agentPort), "--worker-port", strconv.Itoa(workerPort),
		"--accept-launches", "--accept-generic", "--run-programs", "--engine-cache", cache,
		"--heartbeat", "500ms", "--engine-ports", fmt.Sprintf("%d-%d", ep, ep+20))
	agents.Stdout, agents.Stderr = sc.agentsOut, sc.agentsOut
	if err := agents.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, r := range c.running() {
			c.post("/api/unload", fmt.Sprintf(`{"model":%q}`, r.Model))
		}
		for deadline := time.Now().Add(15 * time.Second); len(c.running()) > 0 && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		agents.Process.Kill()
		agents.Wait()
		if t.Failed() {
			t.Logf("potluck-fake-agents:\n%s", sc.agentsOut.String())
		}
	})
	c.waitFor("the fake agents in the pool", 20*time.Second, func() bool { return sc.activeAgents() >= 2 })

	// 1. toy-chat serves on ps5-a
	if st, body := c.chat("toy-chat", false); st != 200 || !strings.Contains(body, "peers:") {
		t.Fatalf("toy-chat: %d %s", st, body)
	}
	before := c.runningEntryOf("toy-chat")
	if before == nil {
		t.Fatal("toy-chat is not running")
	}
	return &engineCluster{c: c, sc: sc, store: store, cache: cache, prog: prog, before: before}
}

func TestEngineImportWhileRunning(t *testing.T) {
	ec := startEngineCluster(t)
	c, sc, store, cache, prog, before := ec.c, ec.sc, ec.store, ec.cache, ec.prog, ec.before

	// 2. pack a folder with the CLI and import it while toy-chat serves
	pkg := t.TempDir()
	os.MkdirAll(filepath.Join(pkg, scriptPlatform), 0o755)
	os.WriteFile(filepath.Join(pkg, scriptPlatform, toyProgram()), prog, 0o644) // no executable bit: --exec gives 0755
	os.WriteFile(filepath.Join(pkg, scriptPlatform, "LICENSE"), []byte("toy licence\n"), 0o644)
	if code, out := c.engineCLI("manifest", pkg, "--engine", "toyx", "--build", "v1", "--exec", toyProgram()); code != 0 {
		t.Fatalf("engine manifest: %d %s", code, out)
	}
	arc := filepath.Join(t.TempDir(), "toyx-v1.tar.gz")
	if code, out := c.engineCLI("pack", pkg, "-o", arc); code != 0 {
		t.Fatalf("engine pack: %d %s", code, out)
	}
	code, out := c.engineCLI("import", arc, "--comment", "e2e import")
	if code != 0 || !strings.Contains(out, "imported toyx/v1") || !strings.Contains(out, "engine activate toyx v1") {
		t.Fatalf("engine import: %d %s", code, out)
	}
	if active, builds, _ := c.engineBuildsOf("toyx"); active != "" || len(builds["v1"]) != 1 {
		t.Fatalf("after import: active %q builds %v", active, builds)
	}
	if st, body := c.chat("toy-chat", false); st != 200 {
		t.Fatalf("toy-chat after the import: %d %s", st, body)
	}
	// the same instance: one start of toy-chat so far, on the same port
	if now := c.runningEntryOf("toy-chat"); now == nil || now["cmd"] != before["cmd"] || now["state"] != "ready" ||
		strings.Count(c.stderr.String(), `msg="instance ready" profile=toy-chat `) != 1 {
		t.Fatalf("toy-chat was restarted by the import:\nbefore %v\nnow    %v", before, now)
	}

	// 3. activate, create a script profile, serve from a node that fetches the set
	if code, out := c.engineCLI("activate", "toyx", "v1"); code != 0 {
		t.Fatalf("engine activate: %d %s", code, out)
	}
	prof, _ := json.Marshal(map[string]any{"id": "toyx-chat", "kind": "script", "script": chatScript(`engine("toyx", build = "v1")`, "ps5-b")})
	if st, body := c.post("/api/config/profiles", string(prof)); st != 200 && st != 201 {
		t.Fatalf("create profile: %d %s", st, body)
	}
	c.waitFor("toyx-chat in the configuration", 10*time.Second, func() bool {
		_, b := c.get("/api/profiles")
		return strings.Contains(b, "toyx-chat")
	})
	if st, body := c.chat("toyx-chat", false); st != 200 || !strings.Contains(body, "peers:") {
		t.Fatalf("toyx-chat: %d %s", st, body)
	}
	if b, err := os.ReadFile(filepath.Join(cache, "ps5-b", "toyx", "v1", scriptPlatform, toyProgram())); err != nil || len(b) != len(prog) {
		t.Fatalf("the node did not fetch the set: %v", err)
	}

	// 4. a second platform merged into toyx/v1
	pkg2 := t.TempDir()
	os.MkdirAll(filepath.Join(pkg2, "linux-arm64-cpu"), 0o755)
	os.WriteFile(filepath.Join(pkg2, "linux-arm64-cpu", "toy-server"), []byte("an arm64 build"), 0o755)
	arc2 := filepath.Join(t.TempDir(), "toyx-v1-arm.tar")
	if code, out := c.engineCLI("pack", pkg2, "-o", arc2, "--manifest", "--engine", "toyx", "--build", "v1"); code != 0 {
		t.Fatalf("pack arm: %d %s", code, out)
	}
	if code, out := c.engineCLI("import", arc2); code != 1 || !strings.Contains(out, "409") {
		t.Fatalf("import into an existing build without --merge: %d %s", code, out)
	}
	if code, out := c.engineCLI("import", arc2, "--merge"); code != 0 || !strings.Contains(out, "added linux-arm64-cpu") {
		t.Fatalf("merge: %d %s", code, out)
	}
	if active, builds, _ := c.engineBuildsOf("toyx"); active != "v1" || strings.Join(builds["v1"], ",") != "linux-amd64-vulkan,linux-arm64-cpu" {
		t.Fatalf("after merge: %q %v", active, builds)
	}
	if st, body := c.chat("toyx-chat", false); st != 200 {
		t.Fatalf("toyx-chat after the merge: %d %s", st, body)
	}

	// 5. removal: refused while in use and while a node holds the set;
	// allowed once none does. v1 is the engine's only build: being active
	// alone does not refuse it (an engine's last build may go), its uses do,
	// each named: the instance, the node, the script that names the engine.
	// The node is named once its heartbeat (every 500 ms) lists the set it
	// fetched for the chat above; until then the other two refuse it.
	var heldCode int
	var heldOut string
	c.waitFor("rm toyx/v1 refused naming ps5-b", 15*time.Second, func() bool {
		heldCode, heldOut = c.engineCLI("rm", "toyx", "v1")
		if heldCode != 1 || !strings.Contains(heldOut, "in use by profile toyx-chat (instance ready)") || !strings.Contains(heldOut, "its script names engine toyx at line") {
			t.Fatalf("rm of the only build while in use: %d %s", heldCode, heldOut)
		}
		return strings.Contains(heldOut, "in use by node ps5-b (holds the set)")
	})
	pkg3 := t.TempDir()
	os.MkdirAll(filepath.Join(pkg3, scriptPlatform), 0o755)
	os.WriteFile(filepath.Join(pkg3, scriptPlatform, toyProgram()), prog, 0o755)
	arc3 := filepath.Join(t.TempDir(), "toyx-v2.tgz")
	if code, out := c.engineCLI("pack", pkg3, "-o", arc3, "--manifest", "--engine", "toyx", "--build", "v2"); code != 0 {
		t.Fatalf("pack v2: %d %s", code, out)
	}
	if code, out := c.engineCLI("import", arc3); code != 0 {
		t.Fatalf("import v2: %d %s", code, out)
	}
	// with another build to make active, the active build is refused as such
	if code, out := c.engineCLI("rm", "toyx", "v1"); code != 1 || !strings.Contains(out, "the active build of its engine") || !strings.Contains(out, "make another build active first") {
		t.Fatalf("rm active beside another build: %d %s", code, out)
	}
	if code, out := c.engineCLI("activate", "toyx", "v2"); code != 0 {
		t.Fatalf("activate v2: %d %s", code, out)
	}
	code, out = c.engineCLI("rm", "toyx", "v1")
	if code != 1 || !strings.Contains(out, "in use by profile toyx-chat (instance ready)") {
		t.Fatalf("rm in use: %d %s", code, out)
	}
	if st, body := c.post("/api/unload", `{"model":"toyx-chat"}`); st != 200 {
		t.Fatalf("unload: %d %s", st, body)
	}
	c.waitFor("toyx-chat gone", 15*time.Second, func() bool { return c.runningEntryOf("toyx-chat") == nil })
	// unloaded, the profile's script still names the build; and ps5-b holds
	// the set (its heartbeat's engine_sets)
	if code, out := c.engineCLI("rm", "toyx", "v1"); code != 1 || !strings.Contains(out, "in use by node ps5-b (holds the set)") ||
		!strings.Contains(out, "profile toyx-chat (stage production): it names build v1 (its script, line") || strings.Contains(out, "instance") {
		t.Fatalf("rm while the script names it: %d %s", code, out)
	}
	if st, body, _ := c.do("DELETE", "/api/config/profiles/toyx-chat", ""); st != 200 {
		t.Fatalf("delete the profile: %d %s", st, body)
	}
	// the profile gone, the node alone keeps it
	if code, out := c.engineCLI("rm", "toyx", "v1"); code != 1 || !strings.Contains(out, "in use by node ps5-b (holds the set)") ||
		strings.Contains(out, "profile toyx-chat") || strings.Contains(out, "ps5-a") {
		t.Fatalf("rm while ps5-b holds it: %d %s", code, out)
	}
	// the node drops it (the fake agent's stand-in for an eviction): the
	// next heartbeat says so and the removal goes ahead
	if err := os.RemoveAll(filepath.Join(cache, "ps5-b", "toyx", "v1")); err != nil {
		t.Fatal(err)
	}
	var rmOut string
	c.waitFor("rm toyx/v1 once ps5-b dropped it", 15*time.Second, func() bool {
		var code int
		code, rmOut = c.engineCLI("rm", "toyx", "v1")
		return code == 0
	})
	if !strings.Contains(rmOut, "removed toyx/v1") {
		t.Fatalf("rm after the node dropped it: %s", rmOut)
	}
	if _, builds, _ := c.engineBuildsOf("toyx"); builds["v1"] != nil || builds["v2"] == nil {
		t.Fatalf("after rm: %v", builds)
	}
	// the audit log has it all
	audit := c.jsonGet("/api/audit?section=engines&limit=100")
	actions := map[string]int{}
	for _, e := range audit["entries"].([]any) {
		actions[e.(map[string]any)["action"].(string)]++
	}
	if actions["import"] != 3 || actions["import_refused"] != 1 || actions["delete"] != 1 || actions["update"] < 2 {
		t.Fatalf("audit actions: %v", actions)
	}

	// 6. a restart: the packages come back, trusted by their stamps
	stamp := filepath.Join(store, ".verified", "toyx", "v2.json")
	st1, err := os.Stat(stamp)
	if err != nil {
		t.Fatalf("no stamp for toyx/v2: %v", err)
	}
	c.restart()
	active, builds, problems := c.engineBuildsOf("toyx")
	if active != "v2" || builds["v2"] == nil || len(problems) != 0 {
		t.Fatalf("after restart: %q %v %v", active, builds, problems)
	}
	if a, b, _ := c.engineBuildsOf("toy"); a != "b1" || b["b1"] == nil {
		t.Fatalf("toy after restart: %q %v", a, b)
	}
	st2, _ := os.Stat(stamp)
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("the stamp was written again at start: the files were hashed, not trusted")
	}
	if !strings.Contains(c.stderr.String(), "skipped=0") {
		t.Fatalf("start-up log has no clean engine store line:\n%s", c.stderr.String())
	}
	c.waitFor("the fake agents back in the pool", 30*time.Second, func() bool { return sc.activeAgents() >= 2 })
	if st, body := c.chat("toy-chat", false); st != 200 {
		t.Fatalf("toy-chat after the restart: %d %s", st, body)
	}
}
