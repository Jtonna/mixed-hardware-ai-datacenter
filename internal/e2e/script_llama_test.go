package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// The llama launch logic as a profile script, end to end: the real
// llm-scheduler, potluck-fake-agents on three nodes, and two profiles of
// one model split over those nodes with its host on the first:
//
//   - ref, kind: llama with host: node: the scheduler's own host and worker
//     launches (the fake agents answer them in process);
//   - scripted, kind: script: the example llama library's hosted_roles
//     (examples/engines/llama/lib/llama.star) in an engine package, whose
//     programs are fakellama (llama-server) and fakeprog (rpc-server), run
//     by the fake agents.
//
// Both answer a chat request. Every launch request the agents received is
// logged (--launch-log), and both profiles' launches are run through the
// real agent launch manager (testutil/agentrender): each node would start
// the same program with the same argv and environment.

// llamaSettings are the cluster settings both profiles' launches read; the
// script gets the same values as literals (a script cannot read them).
const llamaSettings = `  node_host_cache_ram_mib: 64
  ctx_checkpoints: 2
  checkpoint_near_min_step: 32
  ctx_checkpoints_device: 1
  host_no_mmap: true
  worker_model_dir: false
  host_device_first: false
`

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func llamaScriptProfile() string {
	return fmt.Sprintf(`  scripted:
    kind: script
    script: |
      load("@llama//llama.star", "REQUEST_DEFAULTS", "USAGE", "hosted_roles")
      PROF = {"model": "split.gguf", "ctx": 4096, "parallel": 1, "kv_quant": "q8_0", "flash_attn": True,
              "extra_args": ["--temp", "0.6"], "tensor_split": [2, 1, 1]}
      CL = {"node_host_cache_ram_mib": 64, "ctx_checkpoints": 2, "checkpoint_near_min_step": 32,
            "ctx_checkpoints_device": 1, "host_no_mmap": True, "worker_model_dir": False, "host_device_first": False}
      def plan(req, fleet):
          e = engine("llama")
          ids = [fleet.node(n).id for n in ["ps5-a", "ps5-b", "ps5-c"]]
          pl = {"nodes": [{"id": i} for i in ids], "host": ids[0]}
          need = mem(device_mib = 1500)
          roles = hosted_roles(e, fleet, PROF, CL, pl, files.path(PROF["model"]), n_layer = 0,
                               needs = {i: need for i in ids}, server = %q, worker = %q)
          return plan(roles, api = "chat", ready_timeout_s = 60, request_defaults = REQUEST_DEFAULTS, usage = USAGE)
`, exe("llama-server"), exe("rpc-server"))
}

const llamaRefProfile = `  ref:
    model: split.gguf
    ctx: 4096
    kv_quant: q8_0
    flash_attn: true
    extra_args: ["--temp", "0.6"]
    needs_mib: 4500
    host: node
    force_nodes: [ps5-a, ps5-b, ps5-c]
    tensor_split: [2, 1, 1]
`

type loggedLaunch struct {
	Node    string                   `json:"node"`
	Request agentproto.LaunchRequest `json:"request"`
}

func readLaunchLog(t *testing.T, path string) []loggedLaunch {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []loggedLaunch
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var l loggedLaunch
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("launch log: %v: %s", err, sc.Text())
		}
		out = append(out, l)
	}
	return out
}

// addrRE is a worker address of a fake node (loopback, any port).
var addrRE = regexp.MustCompile(`127\.0\.0\.(\d+):\d+`)

func TestScriptLlamaLibraryMatchesLlamaProfile(t *testing.T) {
	lib, err := os.ReadFile(filepath.Join(moduleRoot(), "examples", "engines", "llama", "lib", "llama.star"))
	if err != nil {
		t.Fatal(err)
	}
	fake, err := os.ReadFile(harness.BuildFakeLlama(t))
	if err != nil {
		t.Fatal(err)
	}
	rpc, err := os.ReadFile(agenttest.FakeProg(t))
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {exe("llama-server"): fake, exe("rpc-server"): rpc}},
		Lib:       map[string][]byte{"llama.star": lib}}); err != nil {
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
	c := startCluster(t, options{
		defaults:   "  membership: agents\n" + llamaSettings,
		args:       []string{"--programs-dir", programs},
		ggufModels: true,
		env: map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
			"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": store},
		profiles: llamaRefProfile + llamaScriptProfile(),
		fit:      map[string]string{"split.gguf": "context=1000"},
	})

	hostCaps := []string{agentproto.CapHostLaunch, agentproto.CapHostDeviceLast}
	nodes := []map[string]any{
		node("02:00:00:00:00:01", "ps5-a", 14000), node("02:00:00:00:00:02", "ps5-b", 14000), node("02:00:00:00:00:03", "ps5-c", 14000)}
	nodes[0]["capabilities"] = hostCaps
	nf := filepath.Join(t.TempDir(), "nodes.json")
	b, _ := json.Marshal(map[string]any{"nodes": nodes})
	if err := os.WriteFile(nf, b, 0o644); err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	launchLog := filepath.Join(logDir, "launches.jsonl")
	fakeStarts := filepath.Join(logDir, "fakellama-starts.jsonl")
	fakeRequests := filepath.Join(logDir, "fakellama-requests.jsonl")
	out := &syncBuf{}
	ep := freeLoopbackPort(t)
	cmd := exec.Command(buildFakeAgents(t), "--scheduler", c.url, "--nodes", nf, "--addr-base", "127.0.0.2",
		"--agent-port", strconv.Itoa(agentPort), "--worker-port", strconv.Itoa(workerPort),
		"--accept-launches", "--accept-host", "--accept-generic", "--run-programs", "--engine-cache", t.TempDir(),
		"--launch-log", launchLog, "--heartbeat", "500ms", "--engine-ports", fmt.Sprintf("%d-%d", ep, ep+20))
	cmd.Env = append(os.Environ(), "FAKELLAMA_START_LOG="+fakeStarts, "FAKELLAMA_REQUEST_LOG="+fakeRequests)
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
	sc := &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}
	c.waitFor("the three fake agents in the pool", 20*time.Second, func() bool { return sc.activeAgents() >= 3 })

	// 1. the kind: llama profile: a plain, a streamed and a benchmark
	// request (their bodies are compared with the twin's in 5)
	if status, body := c.chat("ref", false); status != 200 {
		t.Fatalf("ref: %d %s", status, body)
	}
	if status, body := c.chat("ref", true); status != 200 {
		t.Fatalf("ref stream: %d %s", status, body)
	}
	if status, body := benchChat(c, "ref"); status != 200 {
		t.Fatalf("ref benchmark: %d %s", status, body)
	}
	if status, body := c.post("/api/unload", `{"model":"ref"}`); status != 200 {
		t.Fatalf("unload ref: %d %s", status, body)
	}
	c.waitFor("ref unloaded", 20*time.Second, func() bool { return len(c.running()) == 0 })

	// 2. the kind: script profile
	status, body := c.chat("scripted", false)
	if status != 200 {
		t.Fatalf("scripted: %d %s", status, body)
	}
	if got := chatContent(t, body); got == "" {
		t.Fatalf("scripted answered no content: %s", body)
	}

	// 3. the launches each node got
	var ref, scr []loggedLaunch
	for _, l := range readLaunchLog(t, launchLog) {
		switch {
		case strings.HasPrefix(l.Request.Label, "projection: "):
		case l.Request.Role == agentproto.RoleEngine:
			scr = append(scr, l)
		case l.Request.Role == agentproto.RoleHost || l.Request.Role == agentproto.RoleWorker:
			ref = append(ref, l)
		}
	}
	if len(ref) != 3 || len(scr) != 3 {
		t.Fatalf("launches: ref %d, scripted %d, want 3 each: %+v %+v", len(ref), len(scr), ref, scr)
	}
	ip := map[string]string{"ps5-a": "127.0.0.2", "ps5-b": "127.0.0.3", "ps5-c": "127.0.0.4"}
	nameOf := map[string]string{"2": "ps5-a", "3": "ps5-b", "4": "ps5-c"}
	render := func(root *agentrender.Root, l loggedLaunch) agentrender.Started {
		req := l.Request
		req.LaunchID = "ln-e2e"
		if req.Host != nil {
			h := *req.Host
			h.APIKey = "e2ekeye2ekeye2ekey0123"
			req.Host = &h
		}
		if req.Generic != nil {
			g := *req.Generic
			g.APIKey = "e2ekeye2ekeye2ekey0123"
			req.Generic = &g
		}
		n := agentrender.Node{ID: l.Node, Bind: ip[l.Node],
			Device: agentproto.Device{Name: "Vulkan0", Backend: agentproto.BackendVulkan, TotalMiB: 14000, FreeMiB: 13000, SharesSystemMemory: true}}
		if err := root.ModelFile(n.ID, "split.gguf"); err != nil {
			t.Fatal(err)
		}
		st, ref := root.Launch(n, req)
		if ref != "" {
			t.Fatalf("%s refused the %s launch: %s", l.Node, req.Role, ref)
		}
		st.Program = strings.TrimSuffix(st.Program, ".exe")
		for i, a := range st.Args {
			// worker addresses: the port is the agent's choice (the worker port
			// on the old path, one of the engine range for a script role)
			st.Args[i] = addrRE.ReplaceAllStringFunc(a, func(s string) string {
				return "<" + nameOf[addrRE.FindStringSubmatch(s)[1]] + ">"
			})
		}
		return st
	}
	root := agentrender.NewRoot(t.TempDir(), exe("llama-server"), exe("rpc-server"))
	byNode := func(ls []loggedLaunch) map[string]agentrender.Started {
		m := map[string]agentrender.Started{}
		for _, l := range ls {
			m[l.Node] = render(root, l)
		}
		return m
	}
	want, got := byNode(ref), byNode(scr)
	for _, n := range []string{"ps5-a", "ps5-b", "ps5-c"} {
		if !reflect.DeepEqual(want[n], got[n]) {
			t.Errorf("%s:\n kind: llama  %s %q %q\n kind: script %s %q %q", n, want[n].Program, want[n].Args, want[n].Env, got[n].Program, got[n].Args, got[n].Env)
		} else {
			t.Logf("%s: identical: %s %s", n, got[n].Program, strings.Join(got[n].Args, " "))
		}
	}
	if !strings.Contains(strings.Join(got["ps5-a"].Args, " "), "--rpc <ps5-b>,<ps5-c> --device RPC0,RPC1,Vulkan0 --tensor-split 0.25,0.25,0.5") {
		t.Errorf("the host's split is not the expected one (workers first, the host's device last): %q", got["ps5-a"].Args)
	}

	// 4. what fakellama really ran with on ps5-a (the fake agents' own
	// placeholder expansion)
	b, err = os.ReadFile(fakeStarts)
	if err != nil {
		t.Fatal(err)
	}
	var serve []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e struct {
			Mode string
			Argv []string
		}
		if json.Unmarshal([]byte(line), &e) == nil && e.Mode == "serve" {
			serve = e.Argv
		}
	}
	if s := strings.Join(serve, " "); !strings.Contains(s, "--tensor-split 0.25,0.25,0.5") || !strings.Contains(s, "--host 127.0.0.2") {
		t.Fatalf("fakellama ran with %q", serve)
	}

	// 5. the proxy, with requests_live_timings off (the live state): the
	// twin's plain, streamed and benchmark requests reach llama-server in
	// exactly the bytes the kind: llama profile's did (the library sets no
	// request_defaults), and the request log reads the answer through the
	// library's usage mapping.
	if status, body := c.chat("scripted", true); status != 200 {
		t.Fatalf("scripted stream: %d %s", status, body)
	}
	if status, body := benchChat(c, "scripted"); status != 200 {
		t.Fatalf("scripted benchmark: %d %s", status, body)
	}
	b, err = os.ReadFile(fakeRequests)
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e struct{ Path, Body string }
		if json.Unmarshal([]byte(line), &e) == nil && e.Path == "/v1/chat/completions" {
			for _, m := range []string{"ref", "scripted"} {
				if strings.Contains(e.Body, fmt.Sprintf(`"model":%q`, m)) {
					// the model name is the one byte apart by design
					bodies[m] = append(bodies[m], strings.Replace(e.Body, fmt.Sprintf(`"model":%q`, m), `"model":"M"`, 1))
				}
			}
		}
	}
	sent := func(stream bool) string {
		return fmt.Sprintf(`{"model":"M","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, stream)
	}
	if want := []string{sent(false), sent(true), sent(true)}; !reflect.DeepEqual(bodies["ref"], want) || !reflect.DeepEqual(bodies["scripted"], want) {
		t.Fatalf("llama-server received (plain, stream, benchmark):\n kind: llama  %q\n kind: script %q\nwant both %q", bodies["ref"], bodies["scripted"], want)
	}
	var row map[string]any
	c.waitFor("the streamed request's row", 10*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=scripted")
		if json.Unmarshal([]byte(b), &page) != nil {
			return false
		}
		for _, r := range page.Requests {
			if r["profile"] == "scripted" && r["stream"] == true && r["status"] == "done" {
				row = r
				return true
			}
		}
		return false
	})
	// fakellama's figures (testutil/fakellama/server.go timingsOf, usageOf)
	for k, want := range map[string]float64{"tokens_in": 10, "tokens_reused": 0, "tokens_out": 5, "prefill_tps": 2000, "decode_tps": 100} {
		if got, _ := row[k].(float64); got != want {
			t.Errorf("request log %s = %v, want %v (row %v)", k, row[k], want, row)
		}
	}
	if ft, _ := row["first_token_at"].(float64); ft == 0 {
		t.Errorf("no first token time: %v", row)
	}
	// the engine reported its rates: they win, nothing is marked derived
	for _, k := range []string{"decode_tps_derived", "prefill_tps_derived", "first_token_from_data", "message"} {
		if v, ok := row[k]; ok {
			t.Errorf("request log %s = %v on a row whose engine reported its rates", k, v)
		}
	}
}

// benchChat is a streamed chat sent as a benchmark's request (X-Bench-Run).
func benchChat(c *cluster, model string) (int, string) {
	c.t.Helper()
	req, err := http.NewRequest("POST", c.url+"/v1/chat/completions",
		strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, model)))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Bench-Run", "run-twin")
	resp, err := c.client.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
