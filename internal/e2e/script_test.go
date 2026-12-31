package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// Engine-agnostic profiles (kind: script) end to end: the real llm-scheduler
// binary with an engine store holding one test package, and the
// potluck-fake-agents binary with --accept-generic, whose fake engine
// answers the launched port. Nothing in the scheduler names the engine.

var (
	fakeAgentsOnce sync.Once
	fakeAgentsBin  string
	fakeAgentsErr  error
)

// buildFakeAgents builds cmd/potluck-fake-agents once per test binary.
func buildFakeAgents(t *testing.T) string {
	t.Helper()
	fakeAgentsOnce.Do(func() {
		name := "potluck-fake-agents"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		fakeAgentsBin = filepath.Join(buildDir, name)
		cmd := exec.Command("go", "build", "-o", fakeAgentsBin, "./cmd/potluck-fake-agents")
		cmd.Dir = moduleRoot()
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeAgentsErr = fmt.Errorf("building potluck-fake-agents: %v\n%s", err, out)
		}
	})
	if fakeAgentsErr != nil {
		t.Fatal(fakeAgentsErr)
	}
	return fakeAgentsBin
}

// scriptPlatform is the platform the fake nodes register with, and the key
// the test package lists its program under.
const scriptPlatform = "linux-amd64-vulkan"

// engineStore makes an engine store with the test engine "toy" (build b1)
// and returns its folder (LLM_SCHEDULER_ENGINES_DIR).
func engineStore(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {"toy-server": []byte("a program")}}}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := enginestore.Open(dir).Import(src); err != nil {
		t.Fatal(err)
	}
	return dir
}

// toyScript serves api on the node named node with the given device need.
func toyScript(node, api string, deviceMiB int) string {
	return fmt.Sprintf(`
    script: |
      def plan(req, fleet):
          e = engine("toy")
          r = role(fleet.node(%q), e, program = "toy-server",
                   args = ["--listen", BIND, "--port", PORT], env = {"API_KEY": KEY},
                   needs = mem(device_mib = %d))
          return plan([r], api = %q, ready_timeout_s = 30)
`, node, deviceMiB, api)
}

type scriptCluster struct {
	*cluster
	agentPort, workerPort int
}

// startScriptCluster runs the scheduler (membership agents, the engine
// store, a verified program release) with profiles, and the fake agents of
// nodes (potluck-fake-agents --accept-generic --accept-launches).
func startScriptCluster(t *testing.T, profiles string, nodes []map[string]any, fit map[string]string) *scriptCluster {
	t.Helper()
	return startScriptClusterWith(t, "", profiles, nodes, fit)
}

// startScriptClusterWith is startScriptCluster with extra lines under
// "defaults:" (each indented two spaces and ending in a newline).
func startScriptClusterWith(t *testing.T, defaults, profiles string, nodes []map[string]any, fit map[string]string) *scriptCluster {
	t.Helper()
	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	c := startCluster(t, options{
		defaults: "  membership: agents\n" + defaults,
		args:     []string{"--programs-dir", programs},
		env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
			"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": engineStore(t)},
		profiles: profiles,
		fit:      fit,
	})
	sc := &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}
	if len(nodes) > 0 {
		sc.startFakeAgents(nodes)
	}
	return sc
}

func (c *scriptCluster) startFakeAgents(nodes []map[string]any) {
	t := c.t
	t.Helper()
	nf := filepath.Join(t.TempDir(), "nodes.json")
	b, _ := json.Marshal(map[string]any{"nodes": nodes})
	if err := os.WriteFile(nf, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out := &syncBuf{}
	ep := freeLoopbackPort(t)
	cmd := exec.Command(buildFakeAgents(t), "--scheduler", c.url, "--nodes", nf, "--addr-base", "127.0.0.2",
		"--agent-port", strconv.Itoa(c.agentPort), "--worker-port", strconv.Itoa(c.workerPort),
		"--accept-launches", "--accept-generic", "--heartbeat", "500ms", "--engine-ports", fmt.Sprintf("%d-%d", ep, ep+20))
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("potluck-fake-agents:\n%s", out.String())
		}
	})
	c.waitFor("the fake agents in the pool", 20*time.Second, func() bool { return c.activeAgents() >= len(nodes) })
}

// activeAgents counts the active agent nodes with a memory figure.
func (c *scriptCluster) activeAgents() int {
	st := c.jsonGet("/api/status")
	n := 0
	for _, nd := range st["view"].(map[string]any)["nodes"].([]any) {
		if ag, ok := nd.(map[string]any)["agent"].(map[string]any); ok && ag["state"] == "active" && nd.(map[string]any)["free_mib"].(float64) > 0 {
			n++
		}
	}
	return n
}

func node(id, name string, memMiB int) map[string]any {
	return map[string]any{"id": id, "name": name, "mem_total_mib": memMiB, "mem_available_mib": memMiB - 500, "platform": scriptPlatform}
}

func jsonOf(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}

// runningScript is the script object of profile's /running entry.
func (c *scriptCluster) runningScript(profile string) map[string]any {
	doc := c.jsonGet("/running")
	for _, r := range doc["running"].([]any) {
		e := r.(map[string]any)
		if e["model"] == profile {
			s, _ := e["script"].(map[string]any)
			return s
		}
	}
	return nil
}

// TestScriptProfileLoadChatUnload: a one-node script profile loads on the
// node its script names, answers chat through /v1 with its per-launch key,
// shows its plan, and unloads.
func TestScriptProfileLoadChatUnload(t *testing.T) {
	c := startScriptCluster(t, "  toy-chat:\n    kind: script\n"+toyScript("ps5-a", "chat", 4000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)

	// the plan before any load: the script ran, and the load would start
	status, body := c.post("/api/plan", `{"model":"toy-chat"}`)
	if status != 200 || !strings.Contains(body, `"toy"`) || !strings.Contains(body, `"start"`) {
		t.Fatalf("plan: %d %s", status, body)
	}
	status, body = c.chat("toy-chat", false)
	if status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	ans := jsonOf(t, body)
	if ans["fake_engine"] != "toy" || ans["build"] != "b1" || ans["path"] != "/v1/chat/completions" {
		t.Fatalf("not the toy engine's answer: %s", body)
	}
	s := c.runningScript("toy-chat")
	if s == nil || s["api"] != "chat" {
		t.Fatalf("/running script view: %v", s)
	}
	roles := s["roles"].([]any)
	r0 := roles[0].(map[string]any)
	if r0["engine"] != "toy" || r0["build"] != "b1" || r0["runtime"] != "program" || r0["node_name"] != "ps5-a" || r0["device_mib"].(float64) != 4000 {
		t.Fatalf("role view: %v", r0)
	}
	models := c.jsonGet("/v1/models")
	found := false
	for _, m := range models["data"].([]any) {
		if e := m.(map[string]any); e["id"] == "toy-chat" && e["family"] == "chat" {
			found = true
		}
	}
	if !found {
		t.Fatalf("/v1/models has no chat family for toy-chat: %v", models)
	}
	// a route outside the family
	status, body = c.post("/v1/images/generations", `{"model":"toy-chat","prompt":"x"}`)
	if status != 400 || !strings.Contains(body, "chat family") {
		t.Fatalf("images on a chat profile: %d %s", status, body)
	}
	// the key never shows
	if _, b := c.get("/running"); strings.Contains(b, "api_key") {
		t.Fatal("/running shows a key field")
	}
	if status, body := c.post("/api/unload", `{"model":"toy-chat"}`); status != 200 {
		t.Fatalf("unload: %d %s", status, body)
	}
	c.waitFor("toy-chat gone", 15*time.Second, func() bool { return c.runningScript("toy-chat") == nil && len(c.running()) == 0 })
}

// TestScriptProfileImagesOneAtATime: an images profile takes one request at
// a time; the second waits in the queue and is then served.
func TestScriptProfileImagesOneAtATime(t *testing.T) {
	c := startScriptCluster(t, "  toy-img:\n    kind: script\n"+toyScript("ps5-a", "images", 3000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	// load it first, so both requests find it ready
	if status, body := c.post("/v1/images/generations", `{"model":"toy-img","prompt":"warm"}`); status != 200 {
		t.Fatalf("first: %d %s", status, body)
	}
	type res struct {
		status int
		body   string
	}
	out := make(chan res, 2)
	t0 := time.Now()
	for i := 0; i < 2; i++ {
		go func() {
			s, b := c.post("/v1/images/generations", `{"model":"toy-img","prompt":"p","n":2,"fake_delay_ms":800}`)
			out <- res{s, b}
		}()
	}
	for i := 0; i < 2; i++ {
		r := <-out
		if r.status != 200 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		if a := jsonOf(t, r.body); a["concurrent"].(float64) != 1 || len(a["data"].([]any)) != 2 {
			t.Fatalf("the engine had more than one job at once, or no images: %s", r.body)
		}
	}
	if took := time.Since(t0); took < 1600*time.Millisecond {
		t.Fatalf("two 800 ms jobs took %v: they ran side by side", took)
	}
	// a chat route on an images profile
	if status, body := c.chat("toy-img", false); status != 400 || !strings.Contains(body, "images family") {
		t.Fatalf("chat on an images profile: %d %s", status, body)
	}
}

// TestScriptProfileErrorRefusesTheLoad: a script that fails refuses the
// load with its message and position; nothing is launched.
func TestScriptProfileErrorRefusesTheLoad(t *testing.T) {
	c := startScriptCluster(t, `  broken:
    kind: script
    script: |
      def plan(req, fleet):
          fail("no room for the toy today")
`, []map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	status, body := c.chat("broken", false)
	if status != 503 || !strings.Contains(body, "no room for the toy today") || !strings.Contains(body, "script refused") {
		t.Fatalf("chat: %d %s", status, body)
	}
	if !strings.Contains(body, ":2:") {
		t.Fatalf("the position of the failure is in the answer: %s", body)
	}
	if status, body := c.post("/api/plan", `{"model":"broken"}`); status != 200 || !strings.Contains(body, `"reject"`) || !strings.Contains(body, "no room for the toy today") {
		t.Fatalf("plan: %d %s", status, body)
	}
	c.waitFor("the refusal in the audit log", 5*time.Second, func() bool {
		_, b := c.get("/api/audit?section=runtime")
		return strings.Contains(b, "load_refused") && strings.Contains(b, "no room for the toy today")
	})
}

// TestScriptProfileNodeWithoutCapability: a node whose agent does not list
// generic_launch is refused with a reason naming the capability.
func TestScriptProfileNodeWithoutCapability(t *testing.T) {
	c := startScriptCluster(t, "  toy-chat:\n    kind: script\n"+toyScript("ps5-old", "chat", 1000), nil, nil)
	a := &fakeagent.Agent{ID: "02:00:00:00:00:09", Name: "ps5-old", Addr: "127.0.0.2",
		AgentPort: c.agentPort, WorkerPort: c.workerPort, Potluck: c.url, MemAvail: 14000,
		GPUs:    []agentproto.GPU{{Vendor: "amd", Integrated: true}},
		Devices: []agentproto.Device{{Name: "Vulkan0", Backend: "vulkan", TotalMiB: 14336, FreeMiB: 14000, SharesSystemMemory: true}}}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	c.waitFor("the old agent in the pool", 10*time.Second, func() bool { return c.activeAgents() == 1 })
	status, body := c.chat("toy-chat", false)
	if status != 503 || !strings.Contains(body, "generic_launch") || !strings.Contains(body, "node not capable") {
		t.Fatalf("chat: %d %s", status, body)
	}
}

// TestScriptProfileNeverFitsItsNamedNode: a script that pins its role to a
// node by name, with a need that node can never hold, is refused at once
// as does-not-fit (the queued case, a node short now, is the scheduler's
// unit test TestScript_DiscreteNodeRAMShortWaitsThenTimesOut).
func TestScriptProfileNeverFitsItsNamedNode(t *testing.T) {
	c := startScriptCluster(t, "  never:\n    kind: script\n"+toyScript("ps5-a", "chat", 40000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	status, body := c.chat("never", false)
	if status != 503 || !strings.Contains(body, "can never fit") {
		t.Fatalf("never fits: %d %s", status, body)
	}
}

// TestScriptProfileEvictionWithLlama: a script instance and a llama
// (fakellama) profile that do not fit one node together evict each other,
// both ways.
func TestScriptProfileEvictionWithLlama(t *testing.T) {
	checkScriptEviction(t, `  big:
    model: big.gguf
    ctx: 4096
    force_nodes: [ps5-a]
`, map[string]string{"big.gguf": "context=9000"})
}

// The same between two script instances.
func TestScriptProfileEvictionOfAScript(t *testing.T) {
	checkScriptEviction(t, "  big:\n    kind: script\n"+toyScript("ps5-a", "chat", 9000), nil)
}

func checkScriptEviction(t *testing.T, big string, fit map[string]string) {
	c := startScriptCluster(t, big+`  toy-chat:
    kind: script
`+toyScript("ps5-a", "chat", 9000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, fit)
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big: %d %s", status, body)
	}
	if status, body := c.chat("toy-chat", false); status != 200 {
		t.Fatalf("toy-chat (evicts big): %d %s", status, body)
	}
	if got := c.runningModels(); len(got) != 1 || got[0] != "toy-chat:ready" {
		t.Fatalf("running %v, want only toy-chat", got)
	}
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big (evicts toy-chat): %d %s", status, body)
	}
	if got := c.runningModels(); len(got) != 1 || got[0] != "big:ready" {
		t.Fatalf("running %v, want only big", got)
	}
}
