package scheduler

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// ---- harness support for script profiles ----

// scriptView adds agent facts to the harness's fake view (the pool's
// EngineFactsView).
type scriptView struct {
	*fakeView
	facts map[core.NodeID]EngineNodeFacts
}

func (v *scriptView) EngineFacts(id core.NodeID) (EngineNodeFacts, bool) {
	f, ok := v.facts[id]
	return f, ok
}

// fakeEngines is a script.Engines with fixed packages.
type fakeEngines map[string]script.Engine

func (f fakeEngines) Engine(name, build string) (script.Engine, bool) {
	if build == "" {
		build = "b1"
	}
	e, ok := f[name+"/"+build]
	return e, ok
}

// fakeScriptHost is the shared part of a test run's host.
type fakeScriptHost struct {
	engines fakeEngines
	files   map[string]int64
}

func (h *fakeScriptHost) Nodes() []script.NodeFacts { return nil }
func (h *fakeScriptHost) Engines() script.Engines   { return h.engines }
func (h *fakeScriptHost) FileSize(rel string) (int64, bool) {
	n, ok := h.files[rel] // MiB
	return n << 20, ok
}
func (h *fakeScriptHost) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	return []byte(`{"device_mib": 1234}`), nil
}

var testScriptHost = &fakeScriptHost{
	engines: fakeEngines{"fake/b1": {Name: "fake", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string][]string{"linux-x86_64": {"serve"}}, Digests: map[string]string{"linux-x86_64": "d1"}},
		"box/b1": {Name: "box", Build: "b1", Runtime: agentproto.RuntimeContainer, Image: "example.invalid/box@sha256:00"}},
	files: map[string]int64{"m/w.bin": 3000},
}

func (h *harness) runScript(ef effScriptRun) event {
	t0 := time.Now()
	reads := &readLog{}
	plan, err := script.Run(context.Background(), ef.src, ef.req, runHost{nodes: ef.nodes, shared: testScriptHost, measures: ef.measures, reads: reads, place: ef.place}, script.Limits{})
	return evScriptPlanned{profile: ef.profile, gen: ef.gen, plan: plan, err: err, took: time.Since(t0), reads: reads.take()}
}

func (h *harness) runGenericStart(ef effStart) event {
	h.generics = append(h.generics, *ef.generic)
	if h.genericRefuse != nil {
		if err := h.genericRefuse(); err != nil {
			return evChildStarted{iid: ef.iid, err: err}
		}
	}
	if err := h.hostFail; err != nil {
		h.hostFail = nil
		return evChildStarted{iid: ef.iid, err: err}
	}
	addr := ""
	for _, n := range h.view.Nodes() {
		if n.ID == ef.generic.Node {
			addr = strings.TrimSuffix(n.Addr, ":50052") + ":50070"
		}
	}
	ch := &fakeChild{addr: addr, key: ef.generic.Spec.APIKey, port: 50070, argv: append([]string{ef.generic.Spec.Program}, ef.generic.Spec.Args...),
		exitCh: make(chan instance.ExitStatus, 1), healthyCh: make(chan struct{}), gone: make(chan struct{})}
	h.children[ef.iid] = ch
	return evChildStarted{iid: ef.iid, child: ch}
}

// scriptHarness: agents membership, a shared-memory node "a" and a
// discrete-GPU node "d", both with agents that take generic launches.
func scriptHarness(t *testing.T) (*harness, *scriptView) {
	t.Helper()
	h := newHarness(t).nodes(ps5("a", 2, 15000), laptop("d", 7000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	caps := []string{agentproto.CapGenericLaunch}
	sv := &scriptView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{
		"a": {Name: "a", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 15000},
		"d": {Name: "d", Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 6000},
	}}
	h.c.view = sv
	return h, sv
}

// scriptOn is a script that serves api on node with the given needs.
func scriptOn(node, api string, dev, ram int, keep string) string {
	return fmt.Sprintf(`
def plan(req, fleet):
    e = engine("fake")
    r = role(%q, e, program = "serve", args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = %d, ram_mib = %d), name = "serve")
    return plan([r], api = %q, health = "/health", keep = %q, ready_timeout_s = 120)
`, node, dev, ram, api, keep)
}

func (h *harness) scripted(name, src string) *core.Profile {
	p := &core.Profile{Name: name, Kind: core.KindScript, Script: src, Options: map[string]string{}}
	h.cfg.Profiles[name] = p
	return p
}

func (h *harness) lastGeneric() GenericLaunchSpec {
	h.t.Helper()
	if len(h.generics) == 0 {
		h.t.Fatalf("no generic launch")
	}
	return h.generics[len(h.generics)-1]
}

// ---- tests ----

func TestScript_LoadServeUnload(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	w := h.request("s")
	g := h.lastGeneric()
	if g.Node != "a" || g.Spec.Engine != "fake" || g.Spec.Build != "b1" || g.Spec.Program != "serve" || g.Spec.HealthPath != "/health" {
		t.Fatalf("%+v", g)
	}
	if g.Spec.ExpectMiB != 4000 || g.Spec.ExpectRAMMiB != 500 || len(g.Spec.APIKey) < 16 || !slices.Equal(g.Spec.Args, []string{"--port", "{port}"}) || g.Spec.Env["API_KEY"] != "{key}" || g.Spec.ShmMiB != 0 {
		t.Fatalf("%+v", g.Spec)
	}
	// shared memory: the watchdog floor plus device and system need
	if want := int64(h.cfg.Defaults.WatchdogFloorMiB) + 4500; g.MinMemAvailableMiB != want {
		t.Fatalf("min mem %d, want %d", g.MinMemAvailableMiB, want)
	}
	h.wantState("s", "starting")
	if in := h.inst("s"); in.loadDL.Sub(in.created) > 121*time.Second || in.loadTimeout != 120*time.Second {
		t.Fatalf("ready_timeout_s: %v", in.loadTimeout)
	}
	h.healthy("s")
	gr := h.granted(w)
	if gr.Addr != "192.0.2.2:50070" || gr.APIKey != g.Spec.APIKey || gr.Family != FamilyChat {
		t.Fatalf("%+v", gr)
	}
	if h.c.ns("a").holder != "s" {
		t.Fatal("a holds s")
	}
	v := h.c.instScriptView(h.inst("s"))
	if v == nil || v.API != "chat" || len(v.Roles) != 1 || v.Roles[0].Engine != "fake" || v.Roles[0].DeviceMiB != 4000 || v.Roles[0].Node != "a" {
		t.Fatalf("%+v", v)
	}
	h.release(gr)
	h.unloadNow("s")
	h.noInst("s")
	if h.c.ns("a").holder != "" {
		t.Fatal("a is let go")
	}
}

// unloadNow unloads profile by hand and lets its child exit.
func (h *harness) unloadNow(profile string) {
	h.t.Helper()
	if err := h.c.unload(profile, false); err != nil {
		h.t.Fatalf("unload: %v", err)
	}
	h.drain()
	h.step(evViewChanged{})
}

// llamaUp loads llama profile name in agents mode: the worker launches
// report up, the server is healthy, and the lease is returned.
func (h *harness) llamaUp(name string, nodes ...core.NodeID) *grant {
	h.t.Helper()
	w := h.request(name)
	ids := map[core.NodeID]string{}
	for _, n := range nodes {
		ids[n] = "l-" + string(n)
	}
	h.step(evWorkersLaunched{iid: h.lastLaunch().spec.IID, res: WorkerResult{LaunchIDs: ids}})
	h.healthy(name)
	return h.granted(w)
}

func (h *harness) noInst(profile string) {
	h.t.Helper()
	if in := h.c.insts[profile]; in != nil {
		h.t.Fatalf("%s still has an instance (%s)", profile, in.state)
	}
}

func TestScript_ScriptErrorRefusesWithPosition(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", "def plan(req, fleet):\n    fail(\"no GPU fits this\")\n")
	w := h.request("s")
	e := h.failed(w, http.StatusServiceUnavailable, ReasonScriptRefused)
	if !strings.Contains(e.Message, "no GPU fits this") || !strings.Contains(e.Message, ":2") {
		t.Fatalf("message %q: want the script's text and its line", e.Message)
	}
	h.noInst("s")
	h.noEntry("s")
	// a runtime error, not fail()
	h.scripted("r", "def plan(req, fleet):\n    return 1 // 0\n")
	e = h.failed(h.request("r"), http.StatusServiceUnavailable, ReasonScriptRefused)
	if !strings.Contains(e.Message, "the script failed") {
		t.Fatalf("%q", e.Message)
	}
}

func TestScript_NodeWithoutCapabilityRefuses(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["a"]
	f.Capabilities = nil
	sv.facts["a"] = f
	h.scripted("s", scriptOn("a", "chat", 1000, 0, "on_demand"))
	e := h.failed(h.request("s"), http.StatusServiceUnavailable, ReasonNotCapable)
	if !strings.Contains(e.Message, agentproto.CapGenericLaunch) {
		t.Fatalf("%q", e.Message)
	}
	if len(h.generics) != 0 {
		t.Fatal("no launch is sent")
	}
}

func TestScript_NeverFitsRefusesAsDoesNotFit(t *testing.T) {
	h, _ := scriptHarness(t)
	// a holds 16000 MiB with a 1000 MiB headroom: 20000 can never fit
	h.scripted("s", scriptOn("a", "chat", 20000, 0, "on_demand"))
	e := h.failed(h.request("s"), http.StatusServiceUnavailable, ReasonDoesNotFit)
	if !strings.Contains(e.Message, "can never fit") {
		t.Fatalf("%q", e.Message)
	}
}

func TestScript_FitShared_DeviceAndRAMOnePool(t *testing.T) {
	a := ps5("a", 2, 10000)
	need := script.Need{DeviceMiB: 6000, RAMMiB: 4500}
	if ok, why := scriptFits(a, need, 10000, 10000); ok {
		t.Fatal("6000 + 4500 is above 10000 on one pool")
	} else if !strings.Contains(why, "one pool") {
		t.Fatal(why)
	}
	if ok, _ := scriptFits(a, script.Need{DeviceMiB: 6000, RAMMiB: 4000}, 10000, 10000); !ok {
		t.Fatal("10000 fits 10000")
	}
}

func TestScript_FitDiscrete_BothMustFit(t *testing.T) {
	d := laptop("d", 7000)
	if ok, _ := scriptFits(d, script.Need{DeviceMiB: 6000, RAMMiB: 9000}, 6800, 20000); !ok {
		t.Fatal("device and system memory each fit")
	}
	if ok, why := scriptFits(d, script.Need{DeviceMiB: 7000, RAMMiB: 100}, 6800, 20000); ok || !strings.Contains(why, "device memory") {
		t.Fatalf("device short: %v %q", ok, why)
	}
	if ok, why := scriptFits(d, script.Need{DeviceMiB: 100, RAMMiB: 9000}, 6800, 5000); ok || !strings.Contains(why, "system memory") {
		t.Fatalf("system short: %v %q", ok, why)
	}
	if ok, _ := scriptFits(d, script.Need{DeviceMiB: 100, RAMMiB: 9000}, 6800, -1); !ok {
		t.Fatal("an unknown system figure is the agent's to check")
	}
}

func TestScript_DiscreteNodeRAMShortWaitsThenTimesOut(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	f.MemAvailableMiB = 1500 // 1000 floor: 500 above it
	sv.facts["d"] = f
	h.scripted("s", scriptOn("d", "chat", 2000, 2000, "on_demand"))
	h.viewChanged()
	w := h.request("s")
	h.pending(w)
	if len(h.generics) != 0 {
		t.Fatal("nothing starts while the system memory is short")
	}
	h.advance(h.cfg.Defaults.QueueTimeout + time.Second)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if !strings.Contains(e.Message, "system memory") {
		t.Fatalf("%q", e.Message)
	}
}

func TestScript_EvictsLlamaAndIsEvictedByIt(t *testing.T) {
	h, _ := scriptHarness(t)
	h.llama("big", 12000, func(p *core.Profile) { p.ForceNodes, p.TTL = []string{"a"}, ptrDur(0) })
	h.scripted("s", scriptOn("a", "chat", 10000, 0, "on_demand"))
	h.cfg.Defaults.MinHold = 0
	// llama first, then the script profile evicts it
	g := h.llamaUp("big", "a")
	h.release(g)
	w := h.request("s")
	if in := h.c.insts["big"]; in != nil && in.state != stStopping {
		t.Fatalf("big is evicted for s: %s\ntrace:\n%s", in.state, strings.Join(h.trace, "\n"))
	}
	h.settleAll()
	if len(h.generics) != 1 {
		t.Fatalf("the script load starts once a is let go (%d launches)\ntrace:\n%s", len(h.generics), strings.Join(h.trace, "\n"))
	}
	h.healthy("s")
	gs := h.granted(w)
	h.release(gs)
	// and the llama profile evicts the script instance
	w2 := h.request("big")
	h.advance(30 * time.Second) // s's hold (its load took 27 s) ends
	h.viewChanged()
	if in := h.c.insts["s"]; in != nil && in.state != stStopping {
		e := h.c.entries["big"]
		t.Fatalf("s is evicted for big: %s; entry %+v; plan %+v\nlogs:\n%s", in.state, e, h.c.dryPlan("big"), h.logs.all()[max(0, len(h.logs.all())-15):])
	}
	h.settleAll()
	h.wantState("big", "starting")
	_ = w2
}

// settleAll lets stopped children exit and node settle times pass.
func (h *harness) settleAll() {
	h.t.Helper()
	for i := 0; i < 6; i++ {
		h.advance(5 * time.Second)
		h.viewChanged()
	}
}

func TestScript_ImagesOneJobAtATime(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("img", scriptOn("a", "images", 3000, 0, "on_demand"))
	w1 := h.request("img")
	w2 := h.request("img")
	h.healthy("img")
	g1 := h.granted(w1)
	if g1.Family != FamilyImages {
		t.Fatal(g1.Family)
	}
	h.pending(w2)
	w3 := h.request("img")
	h.pending(w3)
	h.release(g1)
	g2 := h.granted(w2)
	h.pending(w3)
	h.release(g2)
	g3 := h.granted(w3)
	h.release(g3)
	h.noEntry("img")
}

func TestScript_KeepAlwaysIsNotUnloadedByTTL(t *testing.T) {
	h, _ := scriptHarness(t)
	p := h.scripted("k", scriptOn("a", "chat", 1000, 0, "always"))
	p.TTL = ptrDur(time.Minute)
	g := h.ready("k")
	h.release(g)
	h.advance(10 * time.Minute)
	h.wantState("k", "ready")
	// still unloadable by hand
	h.unloadNow("k")
	h.noInst("k")
	// on_demand follows the ttl
	h2, _ := scriptHarness(t)
	p2 := h2.scripted("o", scriptOn("a", "chat", 1000, 0, "on_demand"))
	p2.TTL = ptrDur(time.Minute)
	g = h2.ready("o")
	h2.release(g)
	h2.advance(2 * time.Minute)
	h2.settleAll()
	h2.noInst("o")
}

func TestScript_NodeFactsFromLiveState(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["a"]
	f.EngineSets = []script.EngineRef{{Engine: "fake", Build: "b1"}}
	sv.facts["a"] = f
	h.viewChanged()
	nodes := h.c.scriptNodes()
	if len(nodes) != 2 {
		t.Fatalf("%+v", nodes)
	}
	a := nodes[0]
	if a.ID != "a" || !a.SharedMemory || a.Platform != "linux-x86_64" || a.Tier != "1" || len(a.EngineSets) != 1 {
		t.Fatalf("a first (priority 1): %+v", a)
	}
	// the placer's figure: free less headroom; on shared memory the same for RAM
	n, _ := h.c.node("a")
	if want := int64(h.c.liveBudget("a", n)); a.FreeDeviceMiB != want || a.FreeRAMMiB != want {
		t.Fatalf("free %d/%d, want %d", a.FreeDeviceMiB, a.FreeRAMMiB, want)
	}
	d := nodes[1]
	if d.SharedMemory || d.FreeRAMMiB != 6000-int64(h.cfg.Defaults.WatchdogFloorMiB) {
		t.Fatalf("d: %+v", d)
	}
	// a node without an agent is not offered
	delete(sv.facts, "d")
	if got := h.c.scriptNodes(); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}

func TestScript_HostAdapter(t *testing.T) {
	// engines from a real store, with a tool for this platform
	root := t.TempDir()
	plat := DefaultToolsPlatform()
	src := filepath.Join(t.TempDir(), "pkg")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tool := probeToolName() // probe_test.go: a program, not a shell script
	toolSrc := string(probeTool(t))
	must(enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b7",
		Platforms: map[string]map[string][]byte{"linux-x86_64": {"serve": []byte("x")}},
		Tools:     map[string]map[string][]byte{plat: {tool: []byte(toolSrc)}},
		Lib:       map[string][]byte{"helpers.star": []byte("x = 1\n")}}))
	st := enginestore.Open(root)
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.Active("toy"); !ok {
		if err := st.SetActive(enginestore.Ref{Engine: "toy", Build: "b7"}); err != nil {
			t.Fatal(err)
		}
	}
	models := t.TempDir()
	must(os.WriteFile(filepath.Join(models, "w.bin"), make([]byte, 3<<20), 0o644))
	h := &probeHost{deps: ScriptDeps{Engines: st, ToolsPlatform: plat,
		FilePath: func(rel string) (string, bool) { return filepath.Join(models, rel), rel == "w.bin" },
		FileSize: func(rel string) (int64, bool) { return 3 << 20, rel == "w.bin" }, Sandbox: testSandbox()}}
	e, ok := h.Engines().Engine("toy", "")
	if !ok || e.Build != "b7" || e.Runtime != "program" || !slices.Equal(e.Platforms["linux-x86_64"], []string{"serve"}) || string(e.Lib["helpers.star"]) != "x = 1\n" {
		t.Fatalf("%+v %v", e, ok)
	}
	if _, ok := h.Engines().Engine("toy", "nope"); ok {
		t.Fatal("unknown build")
	}
	if n, ok := h.FileSize("w.bin"); !ok || n != 3<<20 {
		t.Fatal(n, ok)
	}
	out, err := h.Probe(context.Background(), "toy", "b7", tool, []string{"{file:w.bin}"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "w.bin") || strings.Contains(string(out), "{file:") {
		t.Fatalf("the file token is the real path: %s", out)
	}
	if _, err := h.Probe(context.Background(), "toy", "b7", tool, []string{"{file:missing.bin}"}); err == nil {
		t.Fatal("a file outside the catalog is refused")
	}
	// the cache wraps it: the second run's same probe is not run again
	cached := script.CacheProbes(h)
	if _, err := cached.Probe(context.Background(), "toy", "b7", tool, []string{"{file:w.bin}"}); err != nil {
		t.Fatal(err)
	}
}

func TestScript_PlanReportRunsTheScript(t *testing.T) {
	h, _ := scriptHarness(t)
	p := h.scripted("s", scriptOn("d", "images", 2000, 0, "on_demand"))
	h.viewChanged()
	plan, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r := h.c.scriptDryPlan(p, &plan, nil, time.Millisecond)
	if r.Action != PlanStart || r.Script == nil || r.Script.API != "images" || !r.Script.Roles[0].Fits || r.HostNode != "d" {
		t.Fatalf("%+v %+v", r, r.Script)
	}
	r = h.c.scriptDryPlan(p, nil, &script.Error{Kind: script.KindFail, Msg: "nope", Pos: "profile.star:3:5"}, 0)
	if r.Action != PlanReject || r.Script == nil || r.Script.Error == nil || r.Script.Error.Pos != "profile.star:3:5" {
		t.Fatalf("%+v", r)
	}
}

func TestScript_LoadOnRefused(t *testing.T) {
	p := &core.Profile{Name: "s", Kind: core.KindScript}
	if e := scriptPinErr(p); e.Status != http.StatusBadRequest || !strings.Contains(e.Message, "script chooses the nodes") {
		t.Fatal(e)
	}
}

// A container role's shm_mib reaches the generic launch; the key goes by env.
func TestScript_ContainerShmMiB(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["a"]
	f.Capabilities = []string{agentproto.CapGenericLaunch, agentproto.CapContainerLaunch}
	sv.facts["a"] = f
	h.scripted("c", `
def plan(req, fleet):
    r = role("a", engine("box"), args = ["--port", PORT], env = {"API_KEY": KEY},
             needs = mem(device_mib = 2000, ram_mib = 3000), shm_mib = 1024)
    return plan([r], api = "chat")
`)
	h.request("c")
	g := h.lastGeneric()
	if g.Spec.Runtime != agentproto.RuntimeContainer || g.Spec.Image != "example.invalid/box@sha256:00" || g.Spec.ShmMiB != 1024 || g.Spec.Env["API_KEY"] != "{key}" {
		t.Fatalf("%+v", g.Spec)
	}
	if v := h.c.instScriptView(h.inst("c")); v == nil || v.Roles[0].ShmMiB != 1024 {
		t.Fatalf("view %+v", v)
	}
}

// A node one of ours holds shows free now (its live budget, with what ours
// uses) and, apart, what it has with ours unloaded; held_by names ours.
func TestScript_NodeFactsOfAHeldNode(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("d", "chat", 3000, 500, "on_demand"))
	h.release(h.ready("s"))
	h.view.modify("d", func(n *core.Node) { n.FreeMiB -= 3000 }) // what s uses shows in the fleet
	h.viewChanged()
	var d script.NodeFacts
	for _, f := range h.c.scriptNodes() {
		if f.ID == "d" {
			d = f
		}
	}
	n, _ := h.c.node("d")
	if d.HeldBy != "s" {
		t.Fatalf("held by %q", d.HeldBy)
	}
	if now, empty := int64(h.c.liveBudget("d", n)), int64(h.c.planBudget("d", n)); d.FreeDeviceMiB != max(now, 0) || d.FreeDeviceMiBIfEvicted != empty || now >= empty {
		t.Fatalf("free now %d (live %d), if evicted %d (plan %d)", d.FreeDeviceMiB, now, d.FreeDeviceMiBIfEvicted, empty)
	}
}

// The plan view of a discrete-GPU role shows its device need beside the
// device budget and its system memory need apart; a shared-memory node adds
// them (one pool).
func TestScript_PlanNeedOnDiscreteAndShared(t *testing.T) {
	h, _ := scriptHarness(t)
	h.viewChanged()
	h.scripted("g", scriptOn("d", "chat", 3000, 2500, "on_demand"))
	r := h.c.scriptDryPlan(h.cfg.Profiles["g"], mustPlan(t, h, "g"), nil, 0)
	if r.NeedMiB != 3000 || r.Script.Roles[0].DeviceMiB != 3000 || r.Script.Roles[0].RAMMiB != 2500 || !r.Script.Roles[0].Fits {
		t.Fatalf("discrete: need %d, role %+v", r.NeedMiB, r.Script.Roles[0])
	}
	h.scripted("s", scriptOn("a", "chat", 1000, 500, "on_demand"))
	if r := h.c.scriptDryPlan(h.cfg.Profiles["s"], mustPlan(t, h, "s"), nil, 0); r.NeedMiB != 1500 {
		t.Fatalf("shared: need %d", r.NeedMiB)
	}
	// loaded, each keeps that figure beside the plan's answer
	for name, want := range map[string]int{"g": 3000, "s": 1500} {
		w := h.request(name)
		h.healthy(name)
		h.granted(w)
		if r := h.c.scriptDryPlan(h.cfg.Profiles[name], nil, nil, 0); r.Action != PlanServe || r.LoadedNeedMiB != want || r.NeedMiB != 0 {
			t.Fatalf("%s loaded: %s, need %d and %d", name, r.Action, r.LoadedNeedMiB, r.NeedMiB)
		}
	}
}

// A node whose system memory is used by something that is not ours: the
// script load does not evict our instance there for nothing (its eviction
// frees no system memory we know of), it waits, and says why.
func TestScript_NoEvictionForMemoryThatIsNotOurs(t *testing.T) {
	h, sv := scriptHarness(t)
	h.view.modify("d", func(n *core.Node) { n.SystemMiB = 16000 }) // with nothing on it, plenty
	h.llama("big", 2000, func(p *core.Profile) { p.ForceNodes, p.TTL = []string{"d"}, ptrDur(0) })
	h.scripted("s", scriptOn("d", "chat", 1000, 3000, "on_demand"))
	h.cfg.Defaults.MinHold = 0
	h.release(h.llamaUp("big", "d"))
	f := sv.facts["d"]
	f.MemAvailableMiB = 1000 + int64(h.cfg.Defaults.WatchdogFloorMiB) // 1000 above the floor: something else took the rest
	sv.facts["d"] = f
	h.viewChanged()
	r := h.c.scriptDryPlan(h.cfg.Profiles["s"], mustPlan(t, h, "s"), nil, 0)
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "evicting big would not make room") || len(r.Victims) != 0 {
		t.Fatalf("plan %s %q victims %v", r.Action, r.Reason, r.Victims)
	}
	h.request("s")
	h.advance(5 * time.Second)
	h.viewChanged()
	if in := h.c.insts["big"]; in == nil || in.state != stReady {
		t.Fatalf("big was evicted for room its eviction cannot give\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
	if e := h.c.entries["s"]; e == nil || !strings.Contains(e.held.text, "evicting big would not make room") {
		t.Fatalf("the waiting entry's reason: %+v", e)
	}
	// once the other program lets go, the same load evicts big
	f.MemAvailableMiB = 6000
	sv.facts["d"] = f
	h.advance(6 * time.Second)
	h.viewChanged()
	if in := h.c.insts["big"]; in != nil && in.state == stReady {
		t.Fatalf("big is still ready with room: %s", in.state)
	}
}

// no_auto_nodes for scripts: fleet.nodes() never offers the node, so a
// script that picks automatically does not land on it; a role on an
// automatic node does not evict an instance that runs on a no_auto node;
// a script that names the node may use it and evict there.
func TestScript_NoAutoNodes(t *testing.T) {
	h, _ := scriptHarness(t)
	h.cfg.NoAutoNodes = []string{"d"}
	h.cfg.Defaults.MinHold = 0
	h.viewChanged()
	for _, f := range h.c.scriptNodes() {
		if (f.ID == "d") != f.NoAuto {
			t.Fatalf("NoAuto of %s: %v", f.ID, f.NoAuto)
		}
	}
	// picking: the first listed node that can run it is never d
	h.scripted("auto", `
def plan(req, fleet):
    ns = [n for n in fleet.nodes(can_run = engine("fake")) if n.shared_memory == False]
    if not ns:
        fail("no automatic discrete node")
    return plan([role(ns[0], engine("fake"), program = "serve", args = ["--port", PORT])], api = "chat")
`)
	if _, err := script.Run(t.Context(), h.cfg.Profiles["auto"].Script, scriptRequest(h.cfg.Profiles["auto"]), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{}); err == nil ||
		!strings.Contains(err.Error(), "no automatic discrete node") {
		t.Fatalf("an automatic pick reached d: %v", err)
	}
	// s1 names d (allowed) and also runs on a
	h.scripted("s1", hostAndWorker(3000, 2000, 500))
	w := h.request("s1")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s1")
	h.release(h.granted(w))
	// evicting: a role on automatic node a does not evict s1, which runs on d
	h.scripted("s2", scriptOn("a", "chat", 1000, 0, "on_demand"))
	r := h.c.scriptDryPlan(h.cfg.Profiles["s2"], mustPlan(t, h, "s2"), nil, 0)
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "also runs on a no_auto node") {
		t.Fatalf("s2 plan %s %q", r.Action, r.Reason)
	}
	h.request("s2")
	h.advance(2 * time.Second)
	h.viewChanged()
	if in := h.c.insts["s1"]; in == nil || in.state != stReady {
		t.Fatalf("s1 was evicted by an automatic role")
	}
	// a script that names d may evict there
	h.scripted("s3", scriptOn("d", "chat", 1000, 0, "on_demand"))
	if r := h.c.scriptDryPlan(h.cfg.Profiles["s3"], mustPlan(t, h, "s3"), nil, 0); r.Action != PlanEvict || len(r.Victims) != 1 || r.Victims[0].Profile != "s1" {
		t.Fatalf("s3 plan %s %q %v", r.Action, r.Reason, r.Victims)
	}
}

// A script's serving role refused reading_devices (the agent reads its
// devices again, or is about to restart for an update) is planned again
// after the hold, as a host launch is: no 502, no backoff, no history.
func TestScript_ReadingDevicesRefusalPlansAgain(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.hostFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment",
		Text: "the agent of a refused the launch of fake/b1: reading_devices: the agent is restarting for an update; try again in a moment"}
	w := h.request("s")
	h.pending(w)
	if _, on := h.c.backoffActive("s"); on {
		t.Fatal("the profile was backed off")
	}
	h.mustLog("host launch refused: the node's agent is reading its devices; planning again", "node", core.NodeID("a"))
	n := len(h.generics)
	h.advance(devicesReadHold - time.Second)
	if len(h.generics) != n {
		t.Fatal("tried again before the hold ended")
	}
	h.advance(2 * time.Second)
	if len(h.generics) != n+1 {
		t.Fatalf("not tried again after the hold: %d launches", len(h.generics))
	}
	h.healthy("s")
	h.granted(w)
}
