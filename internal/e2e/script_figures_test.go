package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// "twin figures" end to end: the real twin tool against the real scheduler,
// whose probes run the llama package's tools (gguf-facts as built from this
// tree, fakellama as llama-fit-params) against rpc-servers that
// potluck-fake-agents start on three nodes. No kind: llama profile takes
// part, and no model is loaded by a measurement.

// goTool builds the program in dir (from the module's root) into a file of
// its own and returns its path.
func goTool(t *testing.T, dir string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), exe(filepath.Base(dir)))
	cmd := exec.Command("go", "build", "-o", out, "./"+dir)
	cmd.Dir, cmd.Env = moduleRoot(), append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", dir, err, b)
	}
	return out
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type figuresCluster struct {
	*scriptCluster
	twin, launchLog string
}

// twinRun is one run of the tool.
type twinRun struct {
	cmd      *exec.Cmd
	out, err *syncBuf
	done     chan int
}

func (c *figuresCluster) figuresOf(args ...string) *twinRun {
	c.t.Helper()
	return c.tool(append([]string{"figures"}, args...)...)
}

func (c *figuresCluster) tool(args ...string) *twinRun {
	c.t.Helper()
	r := &twinRun{cmd: exec.Command(c.twin, append(args, "--api", c.url)...), out: &syncBuf{}, err: &syncBuf{}, done: make(chan int, 1)}
	r.cmd.Stdout, r.cmd.Stderr = r.out, r.err
	if err := r.cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { r.cmd.Process.Kill() })
	go func() { r.cmd.Wait(); r.done <- r.cmd.ProcessState.ExitCode() }()
	return r
}

func (c *figuresCluster) wait(r *twinRun, want int) map[string]any {
	c.t.Helper()
	select {
	case code := <-r.done:
		if code != want {
			c.t.Fatalf("twin %v: exit %d, want %d\n%s", r.cmd.Args[1:], code, want, r.err)
		}
	case <-time.After(90 * time.Second):
		c.t.Fatalf("twin %v did not end\n%s", r.cmd.Args[1:], r.err)
	}
	if want != 0 {
		return nil
	}
	return jsonOf(c.t, r.out.String())
}

func (c *figuresCluster) profiles() map[string]any {
	return c.jsonGet("/api/config/export")["profiles"].(map[string]any)
}

func (c *figuresCluster) revision() float64 {
	return c.jsonGet("/api/config/export")["revision"].(float64)
}

func (c *figuresCluster) queued(profile string) bool {
	q, _ := c.jsonGet("/api/status")["queue"].([]any)
	return slices.ContainsFunc(q, func(e any) bool { return e.(map[string]any)["profile"] == profile })
}

// noRunLeft: no figures profile, nothing queued for one, and no agent was
// ever asked to start anything but rpc-server for one.
func (c *figuresCluster) noRunLeft() {
	c.t.Helper()
	for n := range c.profiles() {
		if strings.HasSuffix(n, "--figures") {
			c.t.Errorf("profile %s is left", n)
		}
	}
	c.nothingLoaded()
}

func (c *figuresCluster) nothingLoaded() {
	c.t.Helper()
	for _, l := range readLaunchLog(c.t, c.launchLog) {
		b, _ := json.Marshal(l.Request)
		if strings.Contains(string(b), "--figures") && (l.Request.Generic == nil || l.Request.Generic.Program != exe("rpc-server")) {
			c.t.Errorf("a figures run launched %s", b)
		}
	}
}

func startFiguresCluster(t *testing.T) *figuresCluster {
	fake, rpc := readAll(t, harness.BuildFakeLlama(t)), readAll(t, agenttest.FakeProg(t))
	facts := readAll(t, goTool(t, "examples/engines/llama/tools/gguf-facts"))
	store := t.TempDir()
	for build, fit := range map[string][]byte{"b1": fake, "b2": buildToyEngine(t)} { // b2's fit tool knows none of the arguments
		src := t.TempDir()
		if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: build,
			Platforms: map[string]map[string][]byte{scriptPlatform: {exe("llama-server"): fake, exe("rpc-server"): append(slices.Clone(rpc), build...)}},
			Tools:     map[string]map[string][]byte{scheduler.DefaultToolsPlatform(): {"llama-fit-params": fit, "gguf-facts": facts}},
			Lib:       map[string][]byte{"llama.star": []byte(lib.Llama)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := enginestore.Open(store).Import(src); err != nil {
			t.Fatal(err)
		}
	}

	profile := func(name, script string, opts map[string]string) string {
		o := map[string]string{"model": "m.gguf", "ctx": "4096", "kv_quant": "q8_0", "flash_attn": "true", "ready_timeout_s": "30"}
		for k, v := range opts {
			o[k] = v
		}
		b, _ := json.Marshal(map[string]any{"kind": "script", "script": script, "options": o, "engines": map[string]string{"llama": "b1"}})
		return "  " + name + ": " + string(b) + "\n"
	}
	on := func(ctx string) map[string]string {
		return map[string]string{"node": "pod-a", "device_mib": "1", "ctx": ctx}
	}
	ps := "  # file: m.gguf\n" + // startCluster writes the model file
		profile("one", profiles.Single, on("4096")) + profile("two", profiles.Single, on("2048")) +
		profile("three", profiles.Single, on("1024")) + profile("four", profiles.Single, on("512")) +
		profile("grp", profiles.GroupSplit, map[string]string{"host_from_group": "true", "group_platform": scriptPlatform, "workers": "1",
			"weight_1": "1", "weight_2": "3", "device_mib_1": "1", "device_mib_2": "1", "n_layer": "4"})

	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	c := startCluster(t, options{
		defaults:   "  membership: agents\n",
		topLevel:   "history_dir: \"" + filepath.ToSlash(filepath.Join(t.TempDir(), "history")) + "\"\n", // twin test reads it
		args:       []string{"--programs-dir", programs},
		ggufModels: true,
		env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort), "LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort),
			"LLM_SCHEDULER_ENGINES_DIR": store, scheduler.EnvProbeUnsandboxedDev: "1"},
		profiles: ps,
	})
	// the probe sandbox reads the model as a user of its own, and the test's
	// folder is its owner's only
	if err := os.Chmod(filepath.Dir(filepath.Dir(c.startLog)), 0o755); err != nil {
		t.Fatal(err)
	}
	fc := &figuresCluster{scriptCluster: &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort},
		twin: goTool(t, "examples/engines/llama/tools/twin"), launchLog: filepath.Join(t.TempDir(), "launches.jsonl")}
	var nodes []map[string]any
	for i, name := range []string{"pod-a", "pod-b", "pod-c"} {
		n := node(fmt.Sprintf("02:00:00:00:00:0%d", i+1), name, 14000)
		n["capabilities"] = []string{agentproto.CapHostLaunch, agentproto.CapHostDeviceLast}
		nodes = append(nodes, n)
	}
	nf := filepath.Join(t.TempDir(), "nodes.json")
	b, _ := json.Marshal(map[string]any{"nodes": nodes})
	if err := os.WriteFile(nf, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	ep := freeLoopbackPort(t)
	cmd := exec.Command(buildFakeAgents(t), "--scheduler", c.url, "--nodes", nf, "--addr-base", "127.0.0.2",
		"--agent-port", strconv.Itoa(agentPort), "--worker-port", strconv.Itoa(workerPort),
		"--accept-launches", "--accept-host", "--accept-generic", "--run-programs", "--engine-cache", t.TempDir(),
		"--launch-log", fc.launchLog, "--heartbeat", "500ms", "--engine-ports", fmt.Sprintf("%d-%d", ep, ep+20))
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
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
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("potluck-fake-agents:\n%s", out.String())
		}
	})
	c.waitFor("the three fake agents in the pool", 20*time.Second, func() bool { return fc.activeAgents() >= 3 })
	// the default: helpers start only for a request that can outwait them
	if status, body, _ := c.do("PATCH", "/api/config/settings", `{"queue_timeout":"10m"}`); status != 200 {
		t.Fatalf("queue_timeout: %d %s", status, body)
	}
	return fc
}

func TestTwinFiguresEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("probes run on Linux")
	}
	c := startFiguresCluster(t)
	optionsOf := func(name string) map[string]any {
		return c.profiles()[name].(map[string]any)["options"].(map[string]any)
	}
	load := func(name string) {
		t.Helper()
		if status, body := c.chat(name, false); status != 200 {
			t.Fatalf("%s: %d %s", name, status, body)
		}
	}
	unload := func(name string) {
		t.Helper()
		if status, body := c.post("/api/unload", fmt.Sprintf(`{"model":%q}`, name)); status != 200 {
			t.Fatalf("unload %s: %d %s", name, status, body)
		}
		c.waitFor(name+" unloaded", 20*time.Second, func() bool { return len(c.running()) == 0 })
	}
	waiting := func(r *twinRun, what string) {
		t.Helper()
		c.waitFor("the tool to wait for "+what, 30*time.Second, func() bool { return strings.Contains(r.err.String(), what) })
	}

	// one node, no --apply: figures beside the old ones, the profile as it was
	before, rev := c.profiles()["one"], c.revision()
	res := c.wait(c.figuresOf("one"), 0)
	part := res["parts"].([]any)[0].(map[string]any)
	if res["applied"] != false || part["total_mib"].(float64) < 200 || part["runtime_mib"].(float64) != 128 {
		t.Fatalf("%v", res)
	}
	if got := c.profiles()["one"]; fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("one changed without --apply: %v", got)
	}
	if got := c.revision(); got != rev+2 {
		t.Errorf("revision %v -> %v, want two more", rev, got)
	}
	c.noRunLeft()

	// --apply: the figures, their build and the pin; then the model loads
	c.wait(c.figuresOf("one", "--apply"), 0)
	o := optionsOf("one")
	if fmt.Sprint(o["device_mib"]) != fmt.Sprint(part["total_mib"]) || o["figures_build"] != "b1" || o["figures_for"] == nil || o["node"] != "pod-a" {
		t.Fatalf("one's options: %v", o)
	}
	c.noRunLeft()
	load("one")
	role := c.runningScript("one")["roles"].([]any)[0].(map[string]any)
	if role["device_mib"] != part["total_mib"] {
		t.Fatalf("one reserves %v, measured %v", role["device_mib"], part["total_mib"])
	}

	// a node that is taken: the run waits, says why and evicts nothing
	r := c.figuresOf("two", "--apply")
	waiting(r, "held by one")
	if c.runningScript("one") == nil {
		t.Fatal("the measurement took one off its node")
	}
	unload("one")
	c.wait(r, 0)
	c.noRunLeft()

	// a group: its host and one more node, a figure per part
	res = c.wait(c.figuresOf("grp", "--apply"), 0)
	if parts, on := res["parts"].([]any), res["nodes"].([]any); len(parts) != 2 || len(on) != 2 || on[0] == on[1] {
		t.Fatalf("%v", res)
	} else if o := optionsOf("grp"); fmt.Sprint(o["device_mib_2"]) != fmt.Sprint(parts[1].(map[string]any)["total_mib"]) || o["buffers_mib"] != nil {
		t.Fatalf("grp's options: %v", o)
	}
	load("grp")
	unload("grp")

	// a build whose tool fails: the reason, and nothing changed or left
	before = c.profiles()["one"]
	r = c.figuresOf("one", "--build", "b2", "--apply")
	c.wait(r, 1)
	if !strings.Contains(r.err.String(), "the measurement failed") || !strings.Contains(r.err.String(), "llama-fit-params") {
		t.Errorf("the failed tool: %s", r.err)
	}
	if got := c.profiles()["one"]; fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("a failed run changed one: %v", got)
	}
	c.noRunLeft()

	// the scheduler restarts while the run waits: it asks again
	load("one")
	r = c.figuresOf("three", "--apply")
	waiting(r, "held by one")
	c.restart()
	c.waitFor("the agents back", 30*time.Second, func() bool { return c.activeAgents() >= 3 })
	if len(c.running()) > 0 {
		unload("one")
	}
	c.wait(r, 0)
	if optionsOf("three")["figures_for"] == nil {
		t.Error("three has no figures after the restart")
	}
	c.noRunLeft()

	// the tool dies: what it leaves never loads, and the next run removes it
	load("one")
	r = c.figuresOf("four")
	waiting(r, "held by one")
	r.cmd.Process.Kill()
	<-r.done
	if c.profiles()["four--figures"] == nil {
		t.Fatal("no leftover to test")
	}
	if r = c.figuresOf("four"); true {
		c.wait(r, 1)
		if !strings.Contains(r.err.String(), "another figures run of four is in progress") {
			t.Errorf("a second run while the first is queued: %s", r.err)
		}
	}
	unload("one")
	c.waitFor("the dead run's request to end", 90*time.Second, func() bool { return !c.queued("four--figures") })
	if status, body := c.chat("four--figures", false); status == 200 {
		t.Fatalf("a leftover answered a chat: %s", body)
	}
	if len(c.running()) != 0 {
		t.Fatalf("a leftover loaded: %v", c.running())
	}
	res = c.wait(c.figuresOf("four"), 0)
	if !strings.Contains(fmt.Sprint(res["notes"]), "removed four--figures, left behind") {
		t.Errorf("notes %v", res["notes"])
	}
	c.noRunLeft()

	// a new model, from no profile at all: profile new, figures, test, promote
	for name, where := range map[string][]string{
		"fresh":   {"--host", "pod-b"},
		"fresh:g": {"--group-platform", scriptPlatform, "--host-from-group", "--workers", "1", "--shares", "3,1", "--n-layer", "4"},
	} {
		args := append([]string{"profile", "new", name, "--build", "b1", "--model", "m.gguf", "--ctx", "2048"}, where...)
		c.wait(c.tool(args...), 0)
		if c.profiles()[name] != nil {
			t.Fatalf("%s: a dry run created it", name)
		}
		c.wait(c.tool(append(args, "--apply")...), 0)
		if status, body := c.chat(name, false); status == 200 || !strings.Contains(body, "device_mib") {
			t.Fatalf("%s loads without figures: %d %s", name, status, body)
		}
		c.wait(c.figuresOf(name, "--apply"), 0)
		// the fake model does not know the capital, and the fake agents have
		// no llama load log: nothing else is wrong with the test
		r = c.tool("test", name, "--file", filepath.Join(t.TempDir(), "tests.jsonl"), "--apply")
		c.wait(r, 1)
		if r.out.String() == "" {
			t.Fatalf("test %s did not run: %s", name, r.err)
		}
		why, _ := jsonOf(t, r.out.String())["why"].([]any)
		if len(why) == 0 || slices.ContainsFunc(why, func(x any) bool {
			return !strings.HasPrefix(x.(string), "the answer") && !strings.Contains(x.(string), "the load log names no device")
		}) {
			t.Fatalf("%s: %v\n%s", name, why, r.err)
		}
		if len(c.running()) != 0 {
			t.Fatalf("%s is left loaded", name)
		}
		if status, body := c.post("/api/config/profiles/"+name+"/promote", `{"comment":"tested"}`); status != 200 {
			t.Fatalf("promote %s: %d %s", name, status, body)
		}
		load(name)
		unload(name)
	}
}
