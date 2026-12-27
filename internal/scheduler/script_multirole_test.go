package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Multi-role plans: a serving role on "a" and a role that does not serve on
// "d", whose address the serving role gets through addr().

func hostAndWorker(hostDev, workerDev, workerRAM int) string {
	return `
def plan(req, fleet):
    e = engine("fake")
    w = role("d", e, program = "serve", name = "worker", args = ["--port", PORT, "--host", BIND],
             needs = mem(device_mib = ` + itoa(workerDev) + `, ram_mib = ` + itoa(workerRAM) + `))
    h = role("a", e, program = "serve", name = "host", serves = True,
             args = ["--port", PORT, "--peer", addr("worker")], env = {"API_KEY": KEY, "PEERS": addr("worker") + ",x"},
             needs = mem(device_mib = ` + itoa(hostDev) + `))
    return plan([w, h], api = "chat", ready_timeout_s = 90)
`
}

// rolesUp answers the helper launches of profile with the given addresses.
func (h *harness) rolesUp(addrs map[core.NodeID]string) {
	h.t.Helper()
	l := h.lastLaunch()
	ids := map[core.NodeID]string{}
	for _, w := range l.spec.Workers {
		ids[w.Node] = "l-" + string(w.Node)
	}
	h.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: ids, Addrs: addrs}})
}

func TestScript_MultiRole_HelpersFirstThenServingWithAddrs(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")

	// both nodes are held at once; only the helper is launched
	if h.c.ns("a").holder != "s" || h.c.ns("d").holder != "s" {
		t.Fatalf("holders a=%q d=%q", h.c.ns("a").holder, h.c.ns("d").holder)
	}
	if len(h.generics) != 0 || len(h.wlaunches) != 1 {
		t.Fatalf("generics %d launches %d: the helper starts first", len(h.generics), len(h.wlaunches))
	}
	l := h.lastLaunch()
	if len(l.spec.Workers) != 1 || l.spec.StartTimeout != 90*time.Second {
		t.Fatalf("%+v", l.spec)
	}
	wt := l.spec.Workers[0]
	if wt.Node != "d" || wt.Role != "worker" || wt.Generic == nil || wt.Generic.Program != "serve" || wt.Generic.ExpectMiB != 2000 || wt.Generic.ExpectRAMMiB != 500 ||
		wt.Generic.HealthPath != "" || !slices.Equal(wt.Generic.Args, []string{"--port", "{port}", "--host", "{bind}"}) || len(wt.Generic.APIKey) < 16 {
		t.Fatalf("helper target %+v %+v", wt, wt.Generic)
	}
	// discrete node: the floor plus the system need
	if want := int64(h.cfg.Defaults.WatchdogFloorMiB) + 500; wt.MinMemAvailableMiB != want {
		t.Fatalf("min mem %d want %d", wt.MinMemAvailableMiB, want)
	}
	h.wantState("s", "starting")

	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	g := h.lastGeneric()
	if g.Node != "a" || g.Role != "host" || !slices.Equal(g.Spec.Args, []string{"--port", "{port}", "--peer", "192.0.2.3:50101"}) ||
		g.Spec.Env["PEERS"] != "192.0.2.3:50101,x" || g.Spec.Env["API_KEY"] != "{key}" || g.Spec.HealthPath != "/health" {
		t.Fatalf("serving launch %+v", g.Spec)
	}
	if g.Spec.APIKey == wt.Generic.APIKey {
		t.Fatal("each launch has its own key")
	}
	h.healthy("s")
	gr := h.granted(w)
	if gr.Addr != "192.0.2.2:50070" {
		t.Fatalf("requests go to the serving role: %+v", gr)
	}
	in := h.inst("s")
	ln := h.c.leaseNodesOf(in)
	if len(ln) != 2 || ln[0].ID != "a" || ln[0].Role != RoleHost || ln[1].ID != "d" || ln[1].Role != RoleHelper {
		t.Fatalf("lease nodes %+v", ln)
	}
	v := h.c.instScriptView(in)
	if len(v.Roles) != 2 || v.Roles[0].Name != "worker" || v.Roles[0].Addr != "192.0.2.3:50101" || v.Roles[1].Addr != "" || !v.Roles[1].Serves {
		t.Fatalf("view %+v", v.Roles)
	}
	if ni := h.c.scriptNeedInfo(in.prof); ni.BaseMiB != 5500 {
		t.Fatalf("need of every role: %+v", ni)
	}
	h.release(gr)

	// unload: the serving role stops first; the helper only after it exited
	h.autoExit = false
	if err := h.c.unload("s", false); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if len(h.wstops) != 0 {
		t.Fatal("the helper is stopped only after the serving role exited")
	}
	h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "terminated", Requested: true})
	h.step(evTick{})
	if len(h.wstops) != 1 || h.wstops[0].iid != in.iid {
		t.Fatalf("helper stop %+v", h.wstops)
	}
	h.noInst("s")
	h.settleAll()
	if h.c.ns("a").holder != "" || h.c.ns("d").holder != "" {
		t.Fatal("both nodes are let go")
	}
}

// A helper that fails to start fails the load (backoff) and lets both nodes
// go; nothing serving was started.
func TestScript_MultiRole_HelperFailsTheLoad(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")
	l := h.lastLaunch()
	h.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: map[core.NodeID]string{"d": "l-d"}, Node: "d",
		Reason: ReasonWorkerExited, Message: "crashed: bad flag", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitCrashed}}})
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	if len(h.generics) != 0 {
		t.Fatal("the serving role never starts")
	}
	h.settleAll()
	h.noInst("s")
	if _, on := h.c.backoffActive("s"); !on {
		t.Fatal("a failed load backs off")
	}
	if h.c.ns("a").holder != "" || h.c.ns("d").holder != "" {
		t.Fatal("nothing left held")
	}
}

// A helper that dies while the instance serves ends the whole instance.
func TestScript_MultiRole_HelperDiesMidServe(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	g := h.granted(w)
	in := h.inst("s")
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "d", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitCrashed, Message: "segfault"}}})
	h.release(g)
	h.settleAll()
	h.noInst("s")
	if len(h.wstops) != 1 {
		t.Fatalf("helper stops %+v", h.wstops)
	}
	if h.c.ns("a").holder != "" || h.c.ns("d").holder != "" {
		t.Fatal("nothing left held")
	}
}

// One role that does not fit: nothing starts and nothing is held.
func TestScript_MultiRole_OneRoleShortStartsNothing(t *testing.T) {
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	f.MemAvailableMiB = 1500 // 1000 floor: 500 above it, the worker wants 2000
	sv.facts["d"] = f
	h.scripted("s", hostAndWorker(3000, 1000, 2000))
	h.viewChanged()
	w := h.request("s")
	h.pending(w)
	if len(h.wlaunches) != 0 || len(h.generics) != 0 {
		t.Fatal("nothing starts")
	}
	for _, id := range []core.NodeID{"a", "d"} {
		if ns := h.c.ns(id); ns.holder != "" || ns.claim != "" {
			t.Fatalf("node %s held %q claimed %q", id, ns.holder, ns.claim)
		}
	}
	rep := h.c.scriptDryPlan(h.cfg.Profiles["s"], mustPlan(t, h, "s"), nil, 0)
	if rep.Action != PlanQueue || !strings.Contains(rep.Reason, "role worker on node d") || len(rep.Placement) != 2 || len(rep.Script.Roles) != 2 ||
		rep.Script.Roles[0].Fits || !rep.Script.Roles[1].Fits {
		t.Fatalf("plan %+v %+v", rep, rep.Script)
	}
	h.advance(h.cfg.Defaults.QueueTimeout + time.Second)
	e := h.failed(w, http.StatusServiceUnavailable, ReasonClusterBusy)
	if !strings.Contains(e.Message, "system memory") {
		t.Fatalf("%q", e.Message)
	}
}

func mustPlan(t *testing.T, h *harness, profile string) *script.Plan {
	t.Helper()
	p := h.cfg.Profiles[profile]
	pl, err := script.Run(t.Context(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return &pl
}

func TestScript_MultiRole_Refusals(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"two roles on one node", `
def plan(req, fleet):
    e = engine("fake")
    w = role("a", e, program = "serve", name = "worker")
    h = role("a", e, program = "serve", name = "host", args = ["--peer", addr("worker")], serves = True)
    return plan([w, h], api = "chat")
`, "both on node a"},
		{"addr in a helper", `
def plan(req, fleet):
    e = engine("fake")
    w = role("d", e, program = "serve", name = "worker", args = ["--host", addr("host")])
    h = role("a", e, program = "serve", name = "host", serves = True)
    return plan([w, h], api = "chat")
`, "only the serving role may use addr()"},
	} {
		h, _ := scriptHarness(t)
		h.scripted("s", tc.src)
		e := h.failed(h.request("s"), http.StatusServiceUnavailable, ReasonScriptRefused)
		if !strings.Contains(e.Message, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, e.Message, tc.want)
		}
		if len(h.wlaunches) != 0 || len(h.generics) != 0 {
			t.Errorf("%s: something started", tc.name)
		}
	}
}

// A multi-role script load evicts an idle llama instance on one of its
// nodes (claiming both nodes), and a llama load evicts it back.
func TestScript_MultiRole_EvictsLlamaAndIsEvictedByIt(t *testing.T) {
	h, _ := scriptHarness(t)
	h.llama("big", 5000, func(p *core.Profile) { p.ForceNodes, p.TTL = []string{"d"}, ptrDur(0) })
	h.scripted("s", hostAndWorker(3000, 4000, 500))
	h.cfg.Defaults.MinHold = 0
	g := h.llamaUp("big", "d")
	h.release(g)
	w := h.request("s")
	if in := h.c.insts["big"]; in != nil && in.state != stStopping {
		t.Fatalf("big is evicted for s: %s\ntrace:\n%s", in.state, strings.Join(h.trace, "\n"))
	}
	if h.c.ns("a").claim != "s" {
		t.Fatalf("the free node is claimed with the held one: a claim %q", h.c.ns("a").claim)
	}
	h.settleAll()
	if len(h.wlaunches) < 2 { // big's own worker launch, then s's helper
		t.Fatalf("s's helper starts once d is let go (%d launches)\ntrace:\n%s", len(h.wlaunches), strings.Join(h.trace, "\n"))
	}
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	gs := h.granted(w)
	h.release(gs)
	// and the llama profile evicts the whole script instance
	h.request("big")
	h.advance(30 * time.Second)
	h.viewChanged()
	if in := h.c.insts["s"]; in != nil && in.state != stStopping {
		t.Fatalf("s is evicted for big: %s", in.state)
	}
	h.settleAll()
	h.noInst("s")
	h.wantState("big", "starting")
	if h.c.ns("a").holder != "" {
		t.Fatal("s's serving node is let go too")
	}
}

// A force unload of the helper's node ends the whole instance, the helper's
// launch stopped with force.
func TestScript_MultiRole_ForceUnloadOfAHelperNode(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	h.release(h.granted(w))
	reply := make(chan forceResult, 1)
	h.step(evForceUnload{node: "d", reply: reply})
	if r := <-reply; r.profile != "s" {
		t.Fatalf("force unload %+v", r)
	}
	h.settleAll()
	h.noInst("s")
	if len(h.wstops) != 1 || !slices.Equal(h.wstops[0].force, []core.NodeID{"d"}) {
		t.Fatalf("helper stop %+v", h.wstops)
	}
}

// The node of a role that does not serve is lost: the instance ends at once.
func TestScript_MultiRole_HelperNodeLost(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	h.release(h.granted(w))
	h.view.modify("d", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.step(evTick{})
	if in := h.c.insts["s"]; in != nil && in.state != stStopping {
		t.Fatalf("s is %s after its helper's node was lost", in.state)
	}
	h.settleAll()
	h.noInst("s")
	if len(h.wstops) != 1 {
		t.Fatalf("helper stops %+v", h.wstops)
	}
}

// role_key("worker") in the serving role's env becomes the worker launch's
// own key, only in the launch sent to the agent: the views keep the token.
func TestScript_MultiRole_RoleKeyReachesTheServingEnvOnly(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", strings.Replace(hostAndWorker(3000, 2000, 500), `env = {"API_KEY": KEY,`, `env = {"API_KEY": KEY, "PEER_KEY": role_key("worker"),`, 1))
	w := h.request("s")
	wt := h.lastLaunch().spec.Workers[0]
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	g := h.lastGeneric()
	if len(wt.Generic.APIKey) < 16 || g.Spec.Env["PEER_KEY"] != wt.Generic.APIKey || g.Spec.Env["API_KEY"] != "{key}" || g.Spec.APIKey == wt.Generic.APIKey {
		t.Fatalf("serving env %v, worker key %q", g.Spec.Env, wt.Generic.APIKey)
	}
	for _, a := range g.Spec.Args {
		if strings.Contains(a, wt.Generic.APIKey) {
			t.Fatalf("the key is on the command line: %v", g.Spec.Args)
		}
	}
	h.healthy("s")
	h.release(h.granted(w))
	v := h.c.instScriptView(h.inst("s"))
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), wt.Generic.APIKey) || !strings.Contains(string(b), "{key:worker}") {
		t.Fatalf("the view holds the key or lost the token: %s", b)
	}
	// a script that hands the key to a role that does not serve is refused
	h.scripted("x", strings.Replace(hostAndWorker(1000, 1000, 0), `name = "worker",`, `name = "worker", env = {"K": role_key("host")},`, 1))
	if _, err := script.Run(t.Context(), h.cfg.Profiles["x"].Script, scriptRequest(h.cfg.Profiles["x"]), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{}); err == nil ||
		!strings.Contains(err.Error(), "only the serving role may hold another role's key") {
		t.Fatalf("err %v", err)
	}
}

// A helper's key in agent text (a bare node's systemd-run failure quotes
// the serving role's env, which holds it) is masked before anything logs,
// stores or answers it.
func TestScript_MultiRole_HelperKeyMaskedInAgentText(t *testing.T) {
	for _, how := range []string{"start", "exit"} {
		t.Run(how, func(t *testing.T) {
			h, _ := scriptHarness(t)
			h.scripted("s", strings.Replace(hostAndWorker(3000, 2000, 500), `env = {"API_KEY": KEY,`, `env = {"API_KEY": KEY, "PEER_KEY": role_key("worker"),`, 1))
			w := h.request("s")
			key := h.lastLaunch().spec.Workers[0].Generic.APIKey
			text := "systemd-run --setenv=PEER_KEY=" + key + " --setenv=API_KEY={key} serve: exec: no such file"
			if how == "start" {
				h.hostFail = errors.New("the agent of a refused the launch of fake/b1: start_failed: " + text)
			}
			h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
			if how == "exit" {
				g := h.lastGeneric()
				if g.Spec.Env["PEER_KEY"] != key {
					t.Fatalf("serving env %v", g.Spec.Env)
				}
				h.exitChild(h.inst("s").iid, instance.ExitStatus{Code: 1, Reason: "crashed: " + text, Tail: []string{text}})
				h.step(evTick{})
			}
			e := h.failed(w, 502, ReasonLoadFailed)
			var all []any = []any{e, h.histLog, h.c.recent}
			for _, r := range h.logs.recs {
				all = append(all, r.Msg, fmt.Sprint(r.Attrs))
			}
			b, _ := json.Marshal(all)
			if strings.Contains(string(b), key) || strings.Contains(e.Message+strings.Join(e.Tail, "\n"), key) {
				t.Fatalf("the helper's key leaked:\n%s", b)
			}
			if !strings.Contains(e.Message+strings.Join(e.Tail, "\n"), "PEER_KEY={key:worker}") {
				t.Fatalf("the masked text is lost: %s %v", e.Message, e.Tail)
			}
		})
	}
}

func TestMaskKeys(t *testing.T) {
	keys := map[string]string{"w1": "aaaaaaaaaaaa", "w2": "aaaaaaaaaaaabbbb", "short": "abc"}
	if got := MaskKeys("x aaaaaaaaaaaabbbb y aaaaaaaaaaaa abc", keys); got != "x {key:w2} y {key:w1} abc" {
		t.Fatalf("%q", got)
	}
	if MaskKeys("", keys) != "" || MaskKeys("aaaaaaaaaaaa", nil) != "aaaaaaaaaaaa" {
		t.Fatal("empty cases")
	}
}

// A helper's reports name its role: the exit text says "role worker", its
// load progress is filed under its host:port (never ""), and its measured
// peak is filed under its own node's kind and role, not the serving node's.
func TestScript_MultiRole_HelperReportsAndPeaks(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", hostAndWorker(3000, 2000, 500))
	w := h.request("s")
	h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
	h.healthy("s")
	g := h.granted(w)
	in := h.inst("s")
	b := int64(10)
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "d", Role: "worker", Load: &agentproto.LoadProgress{BytesLoaded: &b}}})
	if _, ok := in.agentLoad[""]; ok {
		t.Fatal("load progress filed under an empty address")
	}
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "d", Addr: "192.0.2.3:50101", Role: "worker", Load: &agentproto.LoadProgress{BytesLoaded: &b}}})
	if in.agentLoad["192.0.2.3:50101"] == nil {
		t.Fatalf("load progress %v", in.agentLoad)
	}
	in.cyclePeak = map[core.NodeID]int{"a": 700, "d": 1500}
	h.c.noteScriptPeaks()
	if in.script.peak != 700 {
		t.Fatalf("serving peak %d, want the serving node's 700", in.script.peak)
	}
	if got := h.c.scriptPeaks[scriptPeakKey("s", h.c.kinds["a"], in.script.role.Build)]; got != 700 {
		t.Fatalf("serving key %d (%v)", got, h.c.scriptPeaks)
	}
	if got := h.c.scriptPeaks[scriptPeakKey("s/worker", h.c.kinds["d"], "b1")]; got != 1500 {
		t.Fatalf("helper key %d (%v)", got, h.c.scriptPeaks)
	}
	h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: "d", Role: "worker", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitCrashed}}})
	found := false
	for _, e := range h.histLog {
		if strings.HasPrefix(e.Summary, "The role worker of s on") {
			found = true
		}
	}
	if !found {
		b, _ := json.Marshal(h.histLog)
		t.Fatalf("no helper exit naming the role:\n%s", b)
	}
	h.release(g)
	h.settleAll()
}
