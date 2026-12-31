package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// Multi-role script plans end to end: the real llm-scheduler and
// potluck-fake-agents --accept-generic --run-programs, which run the engine
// set's own program (testdata/toyengine) on the fake nodes' addresses. Two
// roles that do not serve (w1, w2) start first; the serving role (host)
// gets their addresses through addr() and, on every chat, checks that both
// answer.

var (
	toyEngineOnce sync.Once
	toyEngineBin  []byte
	toyEngineErr  error
)

// toyProgram is the program's name in the engine set.
func toyProgram() string {
	if runtime.GOOS == "windows" {
		return "toy-server.exe"
	}
	return "toy-server"
}

func buildToyEngine(t *testing.T) []byte {
	t.Helper()
	toyEngineOnce.Do(func() {
		out := filepath.Join(buildDir, toyProgram())
		cmd := exec.Command("go", "build", "-o", out, "./internal/e2e/testdata/toyengine")
		cmd.Dir = moduleRoot()
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			toyEngineErr = fmt.Errorf("building toyengine: %v\n%s", err, b)
			return
		}
		toyEngineBin, toyEngineErr = os.ReadFile(out)
	})
	if toyEngineErr != nil {
		t.Fatal(toyEngineErr)
	}
	return toyEngineBin
}

type splitCluster struct {
	*scriptCluster
	agentsOut *syncBuf
}

// startSplitCluster runs the scheduler with an engine store holding the toy
// engine's real program, and three fake nodes (ps5-a at 127.0.0.2, ps5-b
// at .3, ps5-c at .4) that run it.
func startSplitCluster(t *testing.T, profiles string, fit map[string]string) *splitCluster {
	t.Helper()
	return startSplitClusterOf(t, profiles, fit, splitNodes())
}

func splitNodes() []map[string]any {
	return []map[string]any{
		node("02:00:00:00:00:01", "ps5-a", 14000), node("02:00:00:00:00:02", "ps5-b", 14000), node("02:00:00:00:00:03", "ps5-c", 14000)}
}

// startSplitClusterOf is startSplitCluster with the three nodes given.
func startSplitClusterOf(t *testing.T, profiles string, fit map[string]string, nodes []map[string]any) *splitCluster {
	t.Helper()
	return startProgramCluster(t, buildToyEngine(t), options{profiles: profiles, fit: fit}, nodes)
}

// startProgramCluster is startSplitClusterOf with the toy engine's program
// given, and o's profiles, fit, topLevel, args and env.
func startProgramCluster(t *testing.T, program []byte, o options, nodes []map[string]any) *splitCluster {
	t.Helper()
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {toyProgram(): program}}}); err != nil {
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
	env := map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
		"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": store}
	maps.Copy(env, o.env)
	c := startCluster(t, options{
		defaults: "  membership: agents\n",
		args:     append([]string{"--programs-dir", programs}, o.args...),
		env:      env,
		profiles: o.profiles,
		fit:      o.fit,
		topLevel: o.topLevel,
	})
	sc := &splitCluster{scriptCluster: &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}, agentsOut: &syncBuf{}}
	nf := filepath.Join(t.TempDir(), "nodes.json")
	b, _ := json.Marshal(map[string]any{"nodes": nodes})
	if err := os.WriteFile(nf, b, 0o644); err != nil {
		t.Fatal(err)
	}
	ep := freeLoopbackPort(t)
	cmd := exec.Command(buildFakeAgents(t), "--scheduler", c.url, "--nodes", nf, "--addr-base", "127.0.0.2",
		"--agent-port", strconv.Itoa(agentPort), "--worker-port", strconv.Itoa(workerPort),
		"--accept-launches", "--accept-generic", "--run-programs", "--engine-cache", t.TempDir(),
		"--heartbeat", "500ms", "--engine-ports", fmt.Sprintf("%d-%d", ep, ep+20))
	cmd.Stdout, cmd.Stderr = sc.agentsOut, sc.agentsOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Unload first, so the agents stop the programs they run: killing
		// potluck-fake-agents does not end its children, which would keep
		// running (and, on Windows, keep their files locked).
		for _, r := range c.running() {
			c.post("/api/unload", fmt.Sprintf(`{"model":%q}`, r.Model))
		}
		for deadline := time.Now().Add(15 * time.Second); len(c.running()) > 0 && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond) // the agents' kills land
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("potluck-fake-agents:\n%s", sc.agentsOut.String())
		}
	})
	c.waitFor("the fake agents in the pool", 20*time.Second, func() bool { return sc.activeAgents() >= len(nodes) })
	return sc
}

// splitScript: w1 on ps5-b and w2 on ps5-c do not serve and want their own
// per-launch keys; host on ps5-a serves and gets both addresses and both
// keys (role_key, in its env).
func splitScript(w1MiB, w2MiB int) string {
	return fmt.Sprintf(`
    script: |
      def plan(req, fleet):
          e = engine("toy")
          w1 = role(fleet.node("ps5-b"), e, program = %[1]q, name = "w1", env = {"API_KEY": KEY},
                    args = ["--listen", BIND, "--port", PORT], needs = mem(device_mib = %[2]d))
          w2 = role(fleet.node("ps5-c"), e, program = %[1]q, name = "w2", env = {"API_KEY": KEY},
                    args = ["--listen", BIND, "--port", PORT], needs = mem(device_mib = %[3]d))
          h = role(fleet.node("ps5-a"), e, program = %[1]q, name = "host", serves = True,
                   args = ["--listen", BIND, "--port", PORT, "--peers", addr("w1") + "," + addr("w2")],
                   env = {"API_KEY": KEY, "PEER_KEYS": role_key("w1") + "," + role_key("w2")},
                   needs = mem(device_mib = 2000))
          return plan([w1, w2, h], api = "chat", ready_timeout_s = 30)
`, toyProgram(), w1MiB, w2MiB)
}

// roleAddrs is the addr of each role of profile's /running script view.
func (c *splitCluster) roleAddrs(profile string) map[string]string {
	s := c.runningScript(profile)
	out := map[string]string{}
	if s == nil {
		return out
	}
	for _, r := range s["roles"].([]any) {
		m := r.(map[string]any)
		a, _ := m["addr"].(string)
		out[m["name"].(string)] = a
	}
	return out
}

// chatContent is the content of a chat answer.
func chatContent(t *testing.T, body string) string {
	t.Helper()
	var a struct {
		Choices []struct {
			Message struct{ Content string }
		}
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || len(a.Choices) == 0 {
		t.Fatalf("not a chat answer: %v %s", err, body)
	}
	return a.Choices[0].Message.Content
}

// endedLines are the fake agents' "engine launch ... ended" lines after
// offset, as "<node>:<reason>".
func (c *splitCluster) endedSince(offset int) []string {
	out := c.agentsOut.String()
	if offset > len(out) {
		offset = len(out)
	}
	var ends []string
	for _, l := range strings.Split(out[offset:], "\n") {
		if i := strings.Index(l, "fake agent "); i >= 0 && strings.Contains(l, "ended (") {
			f := strings.Fields(l[i:])
			if len(f) >= 8 { // fake agent <node>: engine launch <id> ended (<reason>)
				ends = append(ends, strings.TrimSuffix(f[2], ":")+":"+strings.Trim(f[7], "()"))
			}
		}
	}
	return ends
}

// TestScriptMultiRole_HostGetsTheWorkersAddrs: a three-node plan; the host
// program reaches both workers at the addresses the scheduler gave it, the
// running view lists every role with its address, and an unload stops the
// host before the workers.
func TestScriptMultiRole_HostGetsTheWorkersAddrs(t *testing.T) {
	c := startSplitCluster(t, "  toy-split:\n    kind: script\n"+splitScript(3000, 3000), nil)
	status, body := c.post("/api/plan", `{"model":"toy-split"}`)
	if status != 200 || !strings.Contains(body, `"start"`) || strings.Count(body, `"fits":true`) != 3 {
		t.Fatalf("plan: %d %s", status, body)
	}
	status, body = c.chat("toy-split", false)
	if status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	addrs := c.roleAddrs("toy-split")
	if !strings.HasPrefix(addrs["w1"], "127.0.0.3:") || !strings.HasPrefix(addrs["w2"], "127.0.0.4:") || addrs["host"] != "" {
		t.Fatalf("role addresses %v", addrs)
	}
	got := chatContent(t, body)
	want := "peers: " + addrs["w1"] + "=ok " + addrs["w2"] + "=ok"
	if got != want {
		t.Fatalf("the host program saw %q, want %q", got, want)
	}
	// the workers' guarded routes refuse a caller without their key
	if resp, err := http.Get("http://" + addrs["w1"] + "/v1/models"); err != nil || resp.StatusCode != 401 {
		t.Fatalf("w1 without its key: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	if s := c.runningScript("toy-split"); len(s["roles"].([]any)) != 3 {
		t.Fatalf("running view %v", s)
	}
	off := len(c.agentsOut.String())
	if status, body := c.post("/api/unload", `{"model":"toy-split"}`); status != 200 {
		t.Fatalf("unload: %d %s", status, body)
	}
	c.waitFor("toy-split gone", 15*time.Second, func() bool { return len(c.running()) == 0 && len(c.endedSince(off)) == 3 })
	ends := c.endedSince(off)
	if !strings.HasPrefix(ends[0], "ps5-a:") {
		t.Fatalf("the serving role stops first: %v", ends)
	}
	// nothing is left on the nodes: a second load starts the same way
	if status, body := c.chat("toy-split", false); status != 200 || !strings.Contains(chatContent(t, body), "=ok") {
		t.Fatalf("second load: %d %s", status, body)
	}
}

// TestScriptMultiRole_WorkerDiesMidServe: a worker that exits while the
// instance serves ends the whole instance; the next request loads it again.
func TestScriptMultiRole_WorkerDiesMidServe(t *testing.T) {
	c := startSplitCluster(t, "  toy-split:\n    kind: script\n"+splitScript(3000, 3000), nil)
	if status, body := c.chat("toy-split", false); status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	w1 := c.roleAddrs("toy-split")["w1"]
	off := len(c.agentsOut.String())
	resp, err := http.Post("http://"+w1+"/exit", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	c.waitFor("the instance gone after w1 died", 20*time.Second, func() bool { return c.runningScript("toy-split") == nil })
	c.waitFor("every role ended", 10*time.Second, func() bool { return len(c.endedSince(off)) >= 2 })
	if !strings.Contains(c.stderr.String(), "worker launch exited") {
		t.Fatalf("the scheduler log names the exit:\n%s", c.stderr.String())
	}
	status, body := c.chat("toy-split", false)
	if status != 200 {
		t.Fatalf("reload after the worker died: %d %s", status, body)
	}
	if a := c.roleAddrs("toy-split"); !strings.Contains(chatContent(t, body), a["w1"]+"=ok") {
		t.Fatalf("new w1 %s not reached: %s", a["w1"], body)
	}
}

// TestScriptMultiRole_OneRoleNeverFits: one role that can never fit its
// node refuses the load; nothing starts on any node and nothing stays held.
func TestScriptMultiRole_OneRoleNeverFits(t *testing.T) {
	c := startSplitCluster(t, "  toy-split:\n    kind: script\n"+splitScript(3000, 40000), nil)
	status, body := c.chat("toy-split", false)
	if status != 503 || !strings.Contains(body, "role w2 can never fit") {
		t.Fatalf("chat: %d %s", status, body)
	}
	if strings.Contains(c.agentsOut.String(), "engine launch") {
		t.Fatalf("a role was launched:\n%s", c.agentsOut.String())
	}
	if len(c.running()) != 0 {
		t.Fatalf("running %v", c.runningModels())
	}
	st := c.jsonGet("/api/status")
	for _, n := range st["view"].(map[string]any)["nodes"].([]any) {
		m := n.(map[string]any)
		if h, _ := m["holder"].(string); h != "" {
			t.Fatalf("node %v held by %s", m["name"], h)
		}
		if cl, _ := m["claimed_by"].(string); cl != "" {
			t.Fatalf("node %v claimed by %s", m["name"], cl)
		}
	}
}

// TestScriptMultiRole_EvictionWithLlama: the split instance evicts a llama
// (fakellama) profile on one of its worker nodes, and the llama profile
// evicts the whole split instance back.
func TestScriptMultiRole_EvictionWithLlama(t *testing.T) {
	checkSplitEviction(t, `  big:
    model: big.gguf
    ctx: 4096
    force_nodes: [ps5-b]
`, map[string]string{"big.gguf": "context=9000"})
}

// The same with a one-role script on that worker node.
func TestScriptMultiRole_EvictionOfAScript(t *testing.T) {
	checkSplitEviction(t, fmt.Sprintf(`  big:
    kind: script
    script: |
      def plan(req, fleet):
          r = role(fleet.node("ps5-b"), engine("toy"), program = %q, env = {"API_KEY": KEY},
                   args = ["--listen", BIND, "--port", PORT], needs = mem(device_mib = 9000))
          return plan([r], api = "chat", ready_timeout_s = 30)
`, toyProgram()), nil)
}

func checkSplitEviction(t *testing.T, big string, fit map[string]string) {
	c := startSplitCluster(t, big+`  toy-split:
    kind: script
`+splitScript(9000, 3000), fit)
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big: %d %s", status, body)
	}
	if status, body := c.chat("toy-split", false); status != 200 || !strings.Contains(chatContent(t, body), "=ok") {
		t.Fatalf("toy-split (evicts big): %d %s", status, body)
	}
	if got := c.runningModels(); len(got) != 1 || got[0] != "toy-split:ready" {
		t.Fatalf("running %v, want only toy-split", got)
	}
	off := len(c.agentsOut.String())
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big (evicts toy-split): %d %s", status, body)
	}
	if got := c.runningModels(); len(got) != 1 || got[0] != "big:ready" {
		t.Fatalf("running %v, want only big", got)
	}
	if ends := c.endedSince(off); len(ends) != 3 || !strings.HasPrefix(ends[0], "ps5-a:") {
		t.Fatalf("every role of toy-split ended, the serving one first: %v", ends)
	}
}

// TestScriptMultiRole_HelperKeysMaskedInAgentErrors: the serving role's
// start fails on its (fake) agent as systemd-run does on a bare node,
// quoting the whole env, which holds both workers' keys (role_key). The
// agent masks only the launch's own key; the scheduler masks the rest
// before it answers, and its log leaves the quoted command line out.
func TestScriptMultiRole_HelperKeysMaskedInAgentErrors(t *testing.T) {
	src := strings.Replace(splitScript(3000, 3000), `"PEER_KEYS": role_key("w1") + "," + role_key("w2")}`,
		`"PEER_KEYS": role_key("w1") + "," + role_key("w2"), "FAKE_START_FAILS": "1"}`, 1)
	if src == splitScript(3000, 3000) {
		t.Fatal("script not changed")
	}
	c := startSplitCluster(t, "  toy-split:\n    kind: script\n"+src, nil)
	status, body := c.chat("toy-split", false)
	if status != 502 || !strings.Contains(body, "start_failed") {
		t.Fatalf("chat: %d %s", status, body)
	}
	keyRE := regexp.MustCompile(`PEER_KEYS=([^ "\\]*)`)
	check := func(what, text string) {
		t.Helper()
		ms := keyRE.FindAllStringSubmatch(text, -1)
		if len(ms) == 0 {
			t.Fatalf("%s does not quote the env:\n%s", what, text)
		}
		for _, m := range ms {
			if m[1] != "{key:w1},{key:w2}" {
				t.Fatalf("%s holds a helper's key: PEER_KEYS=%s", what, m[1])
			}
		}
	}
	check("the 502 answer", body)
	c.waitFor("the failure in the scheduler log", 5*time.Second, func() bool { return strings.Contains(c.stderr.String(), "load failed") })
	if strings.Contains(c.stderr.String(), "PEER_KEYS=") {
		t.Fatalf("the scheduler log quotes the command line:\n%s", c.stderr.String())
	}
	_, st := c.get("/api/status")
	if strings.Contains(st, "PEER_KEYS=") {
		check("/api/status", st)
	}
}
