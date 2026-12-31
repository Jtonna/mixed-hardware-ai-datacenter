package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/progtree"
)

// Script roles on the scheduler's own machine (R4), end to end: the real
// llm-scheduler runs the serving role of two host: server-shaped script
// profiles itself (the toy engine's program for the scheduler's platform
// key, pinned by name and digest in LLM_SCHEDULER_LOCAL_ENGINES), each with an rpc-like
// worker role on a fake node, beside a kind llama host: server profile.

const localPlatform = "scheduler-e2e"

// startLocalCluster is startSplitClusterOf with the toy engine's program
// for the scheduler's platform too, and the allowlist given: "pin" is
// toy@b1 pinned as imported, "" leaves the variable unset, anything else
// is the variable's value.
func startLocalCluster(t *testing.T, profiles string, allowed string) *splitCluster {
	t.Helper()
	return startLocalClusterWith(t, profiles, allowed, nil)
}

// startLocalClusterWith is startLocalCluster with more done to the store
// before the scheduler opens it.
func startLocalClusterWith(t *testing.T, profiles string, allowed string, more func(*enginestore.Dir)) *splitCluster {
	t.Helper()
	src := t.TempDir()
	bin := buildToyEngine(t)
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1",
		Platforms: map[string]map[string][]byte{scriptPlatform: {toyProgram(): bin}, localPlatform: {toyProgram(): bin}}}); err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	// run as root, the scheduler runs these roles as their own user, which
	// must reach the store as on a real data folder (t.TempDir is 0700)
	for _, d := range []string{filepath.Dir(store), store} {
		os.Chmod(d, 0o755)
	}
	st := enginestore.Open(store)
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	if more != nil {
		more(st)
	}
	if allowed == "pin" {
		pkg, _ := st.Get(ref)
		allowed = "toy/b1@sha256:" + enginestore.BuildDigest(pkg)
	}
	agentPort, workerPort := freeLoopbackPort(t), freeLoopbackPort(t)
	programs := progtree.Write(t, t.TempDir(), progtree.Tree{Release: agentproto.Release,
		Llama: "a01665d30de2885879a64eae999067ef3ef5fd4b",
		Folders: map[string]map[string][]byte{
			"agent":        {"potluck-agent-linux-amd64": []byte("agent")},
			scriptPlatform: {"llama-server": []byte("llama-server"), "rpc-server": []byte("rpc-server")},
		}})
	env := map[string]string{"LLM_SCHEDULER_TEST_AGENT_PORT": strconv.Itoa(agentPort),
		"LLM_SCHEDULER_TEST_WORKER_PORT": strconv.Itoa(workerPort), "LLM_SCHEDULER_ENGINES_DIR": store,
		"LLM_SCHEDULER_LOCAL_PLATFORM": localPlatform}
	env["LLM_SCHEDULER_TEST_CGROUP"] = fakeCgroupMount(t)
	if allowed != "" {
		env["LLM_SCHEDULER_LOCAL_ENGINES"] = allowed
	}
	c := startCluster(t, options{defaults: "  membership: agents\n", args: []string{"--programs-dir", programs}, env: env, profiles: profiles})
	sc := &splitCluster{scriptCluster: &scriptCluster{cluster: c, agentPort: agentPort, workerPort: workerPort}, agentsOut: &syncBuf{}}
	nf := filepath.Join(t.TempDir(), "nodes.json")
	b, _ := json.Marshal(map[string]any{"nodes": []map[string]any{
		node("02:00:00:00:00:01", "ps5-a", 14000), node("02:00:00:00:00:02", "ps5-b", 14000), node("02:00:00:00:00:03", "ps5-c", 14000)}})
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
		select {
		case <-c.done: // a test stopped the scheduler itself
		default:
			for _, r := range c.running() {
				c.post("/api/unload", fmt.Sprintf(`{"model":%q}`, r.Model))
			}
			for deadline := time.Now().Add(15 * time.Second); len(c.running()) > 0 && time.Now().Before(deadline); {
				time.Sleep(50 * time.Millisecond)
			}
		}
		time.Sleep(300 * time.Millisecond)
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("potluck-fake-agents:\n%s", sc.agentsOut.String())
		}
	})
	c.waitFor("the three fake agents in the pool", 20*time.Second, func() bool { return sc.activeAgents() >= 3 })
	return sc
}

// serverShapedScript: an rpc-like worker w1 on worker, and the serving
// role on the scheduler's machine, which reaches w1 with its key.
func serverShapedScript(worker string) string {
	return fmt.Sprintf(`
    script: |
      def plan(req, fleet):
          e = engine("toy")
          w1 = role(fleet.node(%[2]q), e, program = %[1]q, name = "w1", env = {"API_KEY": KEY},
                    args = ["--listen", BIND, "--port", PORT], needs = mem(device_mib = 2000))
          h = role(fleet.local(), e, program = %[1]q, name = "host", serves = True,
                   args = ["--listen", BIND, "--port", PORT, "--peers", addr("w1")],
                   env = {"API_KEY": KEY, "PEER_KEYS": role_key("w1")}, needs = mem(ram_mib = 64))
          return plan([w1, h], api = "chat", ready_timeout_s = 30)
`, toyProgram(), worker)
}

// localProfiles are the two script profiles, localBesideBuiltin and
// localBesideCommand a big on the scheduler's machine beside them.
const localProfiles = `  toy-b:
    kind: script
` + "%s" + `  toy-c:
    kind: script
` + "%s"

const localBesideBuiltin = `  big:
    model: big.gguf
    ctx: 4096
    host: server
    force_nodes: [ps5-a]
` + localProfiles

const localBesideCommand = `  big:
    kind: command
    cmd: "${FAKELLAMA} --port ${PORT} --big"
    needs_mib: 1000
` + localProfiles

// bigArgv is the argv of the n-th fakellama start of big (known by flag),
// without the port (the child range is shared, so the port may differ).
func bigArgv(t *testing.T, c *splitCluster, flag string, n int) []string {
	t.Helper()
	var seen int
	for _, s := range c.starts() {
		if !slices.Contains(s.Argv, flag) {
			continue
		}
		if seen++; seen == n {
			out := slices.Clone(s.Argv)
			for i := range out {
				if i > 0 && out[i-1] == "--port" {
					out[i] = "<port>"
				}
			}
			return out
		}
	}
	t.Fatalf("no start %d of big in %v", n, c.starts())
	return nil
}

func TestScriptLocal_TwoServerShapedBesideLlama(t *testing.T) {
	checkTwoServerShaped(t, localBesideBuiltin, "--rpc")
}

func TestScriptLocal_TwoServerShapedBesideACommand(t *testing.T) {
	checkTwoServerShaped(t, localBesideCommand, "--big")
}

// checkTwoServerShaped: profiles hold big, whose process has flag on its
// command line.
func checkTwoServerShaped(t *testing.T, profiles, flag string) {
	c := startLocalCluster(t, fmt.Sprintf(profiles, serverShapedScript("ps5-b"), serverShapedScript("ps5-c")), "pin")

	// the plan: the serving role on the scheduler's machine, which nothing holds
	status, body := c.post("/api/plan", `{"model":"toy-b"}`)
	if status != 200 || !strings.Contains(body, `"action":"start"`) {
		t.Fatalf("plan: %d %s", status, body)
	}

	// big alone first: its argv
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big: %d %s", status, body)
	}
	alone := bigArgv(t, c, flag, 1)
	c.post("/api/unload", `{"model":"big"}`)
	c.waitFor("big unloaded", 15*time.Second, func() bool { return len(c.running()) == 0 })

	for _, p := range []string{"toy-b", "toy-c"} {
		status, body := c.chat(p, false)
		if status != 200 {
			t.Fatalf("%s: %d %s", p, status, body)
		}
		// the host reached its worker with the worker's key
		if got := chatContent(t, body); !strings.Contains(got, "=ok") {
			t.Fatalf("%s: %s", p, got)
		}
	}
	if status, body := c.chat("big", false); status != 200 {
		t.Fatalf("big beside them: %d %s", status, body)
	}
	got := c.runningModels()
	slices.Sort(got)
	if want := []string{"big:ready", "toy-b:ready", "toy-c:ready"}; !slices.Equal(got, want) {
		t.Fatalf("running %v, want %v", got, want)
	}
	if beside := bigArgv(t, c, flag, 2); !slices.Equal(alone, beside) {
		t.Fatalf("big's command line changed beside the script roles:\nalone  %q\nbeside %q", alone, beside)
	}
	// run as root, the roles run as their own user; big as before
	if os.Geteuid() == 0 {
		pids := localChildren(t)
		if len(pids) != 2 {
			t.Fatalf("local roles %v", pids)
		}
		for _, pid := range pids {
			if u := procUID(t, pid); u != "64998" {
				t.Fatalf("a local role runs as uid %s, want 64998", u)
			}
		}
		for _, pid := range bigChildren(t, flag) {
			if u := procUID(t, pid); u != "0" {
				t.Fatalf("big runs as uid %s, want the scheduler's 0", u)
			}
		}
	}
	// every request still answers, the script ones through their keys
	for _, p := range []string{"toy-b", "toy-c", "big"} {
		if status, body := c.chat(p, false); status != 200 {
			t.Fatalf("%s again: %d %s", p, status, body)
		}
	}
	// the serving roles run on the scheduler's machine, the workers on their nodes
	for p, worker := range map[string]string{"toy-b": "02:00:00:00:00:02", "toy-c": "02:00:00:00:00:03"} {
		nodes := map[string]string{}
		for _, r := range c.runningScript(p)["roles"].([]any) {
			m := r.(map[string]any)
			nodes[m["name"].(string)], _ = m["node"].(string)
		}
		if nodes["host"] != "host-1" || nodes["w1"] != worker {
			t.Fatalf("%s roles on %v", p, nodes)
		}
	}
	if n := strings.Count(c.stderr.String(), `msg="starting generic launch"`); n != 2 || strings.Count(c.stderr.String(), "node=host-1 role=host") != 2 {
		t.Fatalf("%d generic launches; want both serving roles on host-1:\n%s", n, c.stderr.String())
	}
	if out := c.agentsOut.String(); strings.Count(out, "--peers") != 0 {
		t.Fatalf("a serving role ran on an agent:\n%s", out)
	}
	// unload one: the other and big stay
	off := len(c.agentsOut.String())
	c.post("/api/unload", `{"model":"toy-b"}`)
	c.waitFor("toy-b unloaded", 15*time.Second, func() bool {
		for _, m := range c.runningModels() {
			if strings.HasPrefix(m, "toy-b:") {
				return false
			}
		}
		return true
	})
	got = c.runningModels()
	slices.Sort(got)
	if want := []string{"big:ready", "toy-c:ready"}; !slices.Equal(got, want) {
		t.Fatalf("running %v, want %v", got, want)
	}
	c.waitFor("toy-b's worker ended", 10*time.Second, func() bool { return len(c.endedSince(off)) == 1 })
	if ends := c.endedSince(off); !strings.HasPrefix(ends[0], "ps5-b:") {
		t.Fatalf("ends %v", ends)
	}
	if status, _ := c.chat("toy-c", false); status != 200 {
		t.Fatalf("toy-c after toy-b went: %d", status)
	}
}

// Without the allowlist (the default), or with one that pins other bytes
// or another build, the plan is refused with its reason, and nothing starts
// anywhere; the status shows the allowlist, read only.
func TestScriptLocal_RefusedWithoutAllowlist(t *testing.T) {
	for name, tc := range map[string]struct{ allowed, want string }{
		"unset": {"", "local launches are off: no engine build is allowed on the scheduler's machine; see docs/script-profiles.md"},
		// dropped at start: the store does not hold them as pinned
		"other bytes": {"toy/b1@sha256:" + strings.Repeat("0", 64), "local launches are off: no engine build is allowed"},
		"other build": {"toy/b2@sha256:" + strings.Repeat("0", 64), "local launches are off: no engine build is allowed"},
		"malformed":   {"toy/*", "local launches are off: the allowlist (LLM_SCHEDULER_LOCAL_ENGINES) is malformed: "},
	} {
		t.Run(name, func(t *testing.T) { refusedLocally(t, tc.allowed, tc.want) })
	}
}

func refusedLocally(t *testing.T, allowed, want string) {
	c := startLocalCluster(t, fmt.Sprintf(localProfiles, serverShapedScript("ps5-b"), serverShapedScript("ps5-c")), allowed)
	status, body := c.chat("toy-b", false)
	if status == 200 || !strings.Contains(body, want) {
		t.Fatalf("toy-b: %d %s\nwant %q", status, body, want)
	}
	_, sys := c.get("/api/system")
	var st struct {
		LocalLaunches struct {
			On      bool
			Off     string
			Env     string
			Allowed []struct{ Entry, Refused string }
			Dropped []struct{ Entry, Refused string }
			Entries []string
		} `json:"local_launches"`
	}
	if err := json.Unmarshal([]byte(sys), &st); err != nil {
		t.Fatal(err)
	}
	ll := st.LocalLaunches
	if ll.Env != "LLM_SCHEDULER_LOCAL_ENGINES" || len(ll.Entries) != 1 || !strings.HasPrefix(ll.Entries[0], "toy/b1@sha256:") || ll.On || len(ll.Allowed) != 0 {
		t.Fatalf("status local_launches %+v", ll)
	}
	if wellFormed := strings.Contains(allowed, "@"); wellFormed != (len(ll.Dropped) == 1) ||
		wellFormed && (ll.Dropped[0].Entry != allowed || !strings.HasPrefix(ll.Dropped[0].Refused, "dropped at start: ")) {
		t.Fatalf("status dropped %+v", ll.Dropped)
	}
	if got := c.runningModels(); len(got) != 0 {
		t.Fatalf("running %v", got)
	}
	if strings.Contains(c.agentsOut.String(), "engine launch") {
		t.Fatalf("an agent launched something:\n%s", c.agentsOut.String())
	}
}

// localChildren are the pids of the processes whose command line holds
// the toy program and "--peers" (the serving roles), from /proc.
func localChildren(t *testing.T) []int {
	t.Helper()
	ents, err := os.ReadDir("/proc")
	if err != nil {
		t.Skip("no /proc")
	}
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		st, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if f := strings.Fields(string(st)); len(f) > 2 && f[2] == "Z" {
			continue // a zombie has ended
		}
		cl := strings.Split(string(b), "\x00")
		if len(cl) > 0 && strings.HasSuffix(cl[0], toyProgram()) && slices.Contains(cl, "--peers") {
			out = append(out, pid)
		}
	}
	return out
}

// A clean shutdown of the scheduler (SIGTERM, as the container runtime
// sends) stops its local roles, as it stops its llama children, and their
// key files go with them; nothing is left running.
func TestScriptLocal_ShutdownStopsTheLocalRole(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("needs /proc")
	}
	c := startLocalCluster(t, fmt.Sprintf(localProfiles, serverShapedScript("ps5-b"), serverShapedScript("ps5-c")), "pin")
	if status, body := c.chat("toy-b", false); status != 200 {
		t.Fatalf("toy-b: %d %s", status, body)
	}
	pids := localChildren(t)
	if len(pids) != 1 {
		t.Fatalf("serving role processes %v, want one", pids)
	}
	keys := filepath.Join(filepath.Dir(c.startLog), "data", "local-launch")
	if ents, _ := os.ReadDir(keys); len(ents) != 1 || !strings.HasSuffix(ents[0].Name(), "-host.key") {
		t.Fatalf("key folder %v", ents)
	}
	if err := interrupt(c.cmd); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	case <-time.After(20 * time.Second):
		t.Fatal("the scheduler did not stop")
	}
	if left := localChildren(t); len(left) != 0 {
		t.Fatalf("serving role still running after the shutdown: %v", left)
	}
	if ents, _ := os.ReadDir(keys); len(ents) != 0 {
		t.Fatalf("key files left: %v", ents)
	}
}

// procUID is the real uid of pid.
func procUID(t *testing.T, pid int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "Uid:"); ok {
			return strings.Fields(v)[0]
		}
	}
	t.Fatalf("no Uid in /proc/%d/status", pid)
	return ""
}

// bigChildren are the running processes whose command line has flag and no
// --peers: big's.
func bigChildren(t *testing.T, flag string) []int {
	t.Helper()
	ents, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		cl := strings.Split(string(b), "\x00")
		if slices.Contains(cl, flag) && !slices.Contains(cl, "--peers") {
			out = append(out, pid)
		}
	}
	if len(out) == 0 {
		t.Fatal("no process of big found")
	}
	return out
}

// toyArchive is a package archive of toy/<build> with program bytes bin
// for every platform the cluster uses.
func toyArchive(t *testing.T, build string, bin []byte) []byte {
	t.Helper()
	src := t.TempDir()
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: build,
		Platforms: map[string]map[string][]byte{scriptPlatform: {toyProgram(): bin}, localPlatform: {toyProgram(): bin}}}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := enginestore.Pack(src, &buf, enginestore.PackOptions{}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// No window between the launch-time check and the exec: while a local
// role of the allowed build is starting (and after, while it runs), its
// instance is a use of the build, so the store refuses to remove it (and an
// import under its name is refused while it exists). The build is not
// active (toy/b2 is), so only the use protects it.
func TestScriptLocal_NoSwapWhileStarting(t *testing.T) {
	slow := strings.Replace(serverShapedScript("ps5-b"), `e = engine("toy")`, `e = engine("toy", "b1")`, 1)
	slow = strings.Replace(slow, `"--peers", addr("w1")]`, `"--peers", addr("w1"), "--start-delay", "4s"]`, 1)
	other := append(append([]byte(nil), buildToyEngine(t)...), []byte("other bytes")...)
	c := startLocalClusterWith(t, fmt.Sprintf(localProfiles, slow, serverShapedScript("ps5-c")), "pin", func(st *enginestore.Dir) {
		src := t.TempDir()
		if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b2",
			Platforms: map[string]map[string][]byte{scriptPlatform: {toyProgram(): other}, localPlatform: {toyProgram(): other}}}); err != nil {
			t.Fatal(err)
		}
		b2, err := st.Import(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetActive(b2); err != nil {
			t.Fatal(err)
		}
	})
	done := make(chan int, 1)
	go func() { s, _ := c.chat("toy-b", false); done <- s }()
	c.waitFor("the local role starting", 20*time.Second, func() bool { return strings.Contains(c.stderr.String(), "node=host-1 role=host") })
	swap := toyArchive(t, "b1", other)
	for i := 0; i < 3; i++ { // during the start delay
		if s, body, _ := c.do("DELETE", "/api/engines/toy/b1", ""); s != 409 || !strings.Contains(body, "profile toy-b (instance") {
			t.Fatalf("delete while starting: %d %s", s, body)
		}
		if s, body, _ := c.do("POST", "/api/engines/import", string(swap)); s == 200 || !strings.Contains(body, "holds other content") {
			t.Fatalf("import over it while starting: %d %s", s, body)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if s := <-done; s != 200 {
		t.Fatalf("toy-b: %d", s)
	}
	if s, body, _ := c.do("DELETE", "/api/engines/toy/b1", ""); s != 409 || !strings.Contains(body, "profile toy-b (instance") {
		t.Fatalf("delete while it runs: %d %s", s, body)
	}
	// unloaded, the build is still a use while a node holds its set (the
	// worker's node, here): the removal waits for the node too. The swap
	// once nothing uses it, and its refusal at the next plan by the digest,
	// is TestLocalLaunch_PinnedBytes (internal/scheduler).
	c.post("/api/unload", `{"model":"toy-b"}`)
	c.waitFor("toy-b unloaded", 20*time.Second, func() bool { return len(c.runningModels()) == 0 })
	// and while the profile's script names it,
	// and while the scheduler machine's allowlist pins it (release review
	// M2: kind local_allowlist, naming the entry)
	if s, body, _ := c.do("DELETE", "/api/engines/toy/b1", ""); s != 409 || strings.Contains(body, "profile toy-b (instance") || !strings.Contains(body, "profile toy-b (stage production): it names build b1 (its script, line") || !strings.Contains(body, "holds the set") ||
		!strings.Contains(body, "the scheduler machine's allowlist (LLM_SCHEDULER_LOCAL_ENGINES) names it: toy/b1@sha256:") || !strings.Contains(body, `"kind":"local_allowlist"`) {
		t.Fatalf("delete once unloaded: %d %s", s, body)
	}
}
