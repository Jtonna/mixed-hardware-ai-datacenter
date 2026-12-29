package scheduler

import (
	"context"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The policy differential (review M4): the same events driven through (a)
// the scheduler's own path for a kind llama profile and (b) the llama
// library's learned_needs for its script twin, through the core's script
// path (rows at ready, the reducer, peaks, kills, restart, build change).
// After every event the figure each would reserve at the next load is
// compared, per node: Go's reservedShares total against the need the
// twin's plan gives the role on that node.
//
// The twin starts from Go's figures with nothing measured: its stated
// need per node is Go's reserved total then (projection, device runtime,
// fill reserve), its buffers the projection's model + context + compute
// (what Go's self-check compares). The projection is a stored row (no
// test oracle, so the self-check runs); the nodes report no MemAvailable,
// so Go reads no device runtime residual (a node-wide figure no profile's
// row can hold: see the design, "for the owner").

const (
	polBuild1, polBuild2 = "aaaaaaa1", "bbbbbbb2"
	polModel             = 6000.0 // the projection's model buffer on each node
	polKV, polCompute    = 700.0, 300.0
)

// polEvent is one load and how it ends, or a restart or a build change.
type polEvent struct {
	what  string             // "load", "restart", "build"
	model map[string]float64 // the logged model buffer per node (polModel when absent)
	gave  int                // what each node gives up while the instance runs
	end   string             // "normal", "crash", "oom", "watchdog"
	node  core.NodeID        // the node killed ("a" when empty)
}

func polLoad(gave int, end string) polEvent { return polEvent{what: "load", gave: gave, end: end} }

func polLogged(a, b float64, gave int) polEvent {
	return polEvent{what: "load", model: map[string]float64{"a": a, "b": b}, gave: gave, end: "normal"}
}

func (e polEvent) String() string {
	switch e.what {
	case "load":
		s := fmt.Sprintf("load gave %d end %s", e.gave, e.end)
		if e.node != "" {
			s += " on " + string(e.node)
		}
		if len(e.model) > 0 {
			s += fmt.Sprintf(" logged %v", e.model)
		}
		return s
	}
	return e.what
}

// logLines are llama-server's buffer lines for the given per-node model
// buffers, the devices named by name(node).
func logLines(nodes []string, model map[string]float64, name func(string) string) []string {
	var out []string
	for _, n := range nodes {
		m, ok := model[n]
		if !ok {
			m = polModel
		}
		d := name(n)
		out = append(out,
			fmt.Sprintf("1.0 I load_tensors: %s model buffer size = %.2f MiB", d, m),
			fmt.Sprintf("1.1 I llama_kv_cache: %s KV buffer size = %.2f MiB", d, polKV),
			fmt.Sprintf("1.2 I sched_reserve: %s compute buffer size = %.2f MiB", d, polCompute))
	}
	return out
}

func polNodes(split bool) []string {
	if split {
		return []string{"a", "b"}
	}
	return []string{"a"}
}

// ---- (a) the Go path ----

type polGo struct {
	t              *testing.T
	h              *harness
	st             *needstore.Store
	split, reserve bool
	build          string
	output         int // the projection's output buffer per device (JSON form), 0 in the text form
}

func newPolGo(t *testing.T, st *needstore.Store, split, reserve bool, build string, restore bool) *polGo {
	h := newHarness(t).nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.c.agents = true
	h.cfg.Defaults.NodeMemoryProjection = config.ProjectionForced
	h.c.proj.oracle = nil
	h.cfg.Defaults.DeviceOverheadMiB = 600
	if reserve {
		h.cfg.Defaults.FillReserveKiBPerToken = 8
	}
	h.c.persist = true
	nodes := polNodes(split)
	h.llama("m", 0, func(p *core.Profile) {
		p.ForceNodes, p.TTL, p.LoadTimeout, p.Ctx = nodes, ptrDur(0), time.Hour, 32768
		if split {
			p.TensorSplit = []int{1, 1}
		}
	})
	h.needs["m"] = NeedInfo{Need: placer.Estimated(8000), FileBytes: 1 << 32, DeviceMiB: 100}
	g := &polGo{t: t, h: h, st: st, split: split, reserve: reserve}
	g.setBuild(build)
	if restore {
		h.c.restoreNeeds(st)
	}
	h.viewChanged()
	return g
}

// setBuild runs llama build b, and puts its projection (the same figures:
// the projection pass of a new build) unless one is stored.
func (g *polGo) setBuild(b string) {
	h := g.h
	g.build = b
	h.c.llamaBuild, h.c.servedBuild = b, b
	h.c.proj.bin, h.c.proj.build = "llama-fit-params", b
	p := h.cfg.Profiles["m"]
	pl := h.forcedPlacement("m")
	in, err := h.c.projectionInput(p, pl, 1<<32)
	if err != nil {
		g.t.Fatal(err)
	}
	if _, ok := h.c.proj.rows[in.key]; ok {
		return
	}
	nodes := polNodes(g.split)
	fig := needstore.ProjectionFigures{ModelMiB: int(polModel), ContextMiB: int(polKV), ComputeMiB: int(polCompute), OutputMiB: g.output}
	var devs []needstore.ProjectionDevice
	for i := range in.devices {
		devs = append(devs, needstore.ProjectionDevice{Name: in.devices[i], Kind: in.kinds[i], Node: nodes[i], ProjectionFigures: fig})
	}
	h.c.putProjection(&projRow{Projection: needstore.Projection{Key: in.key, Shape: in.shape, Doc: needstore.ProjectionDoc{
		Schema: needstore.ProjectionSchema, Key: in.keyDoc, Profile: "m", Argv: in.stored, Devices: devs,
		Host: needstore.ProjectionFigures{ModelMiB: 96}, LlamaBuild: b, ModelBytes: 1 << 32, MeasuredAt: t0}}})
}

func (g *polGo) reserved() map[string]int {
	h := g.h
	rs, _ := h.c.reservedShares(h.cfg.Profiles["m"], h.forcedPlacement("m"))
	if rs == nil {
		g.t.Fatalf("go: no reservation (no projection?)")
	}
	out := map[string]int{}
	for _, r := range rs {
		out[string(r.ID)] = r.Total
	}
	return out
}

func (g *polGo) load(ev polEvent) {
	h := g.h
	w := h.request("m")
	l := h.lastLaunch()
	ids := map[core.NodeID]string{}
	for _, wk := range l.spec.Workers {
		ids[wk.Node] = "l-" + string(wk.Node)
	}
	h.step(evWorkersLaunched{iid: l.spec.IID, res: WorkerResult{LaunchIDs: ids}})
	addr := map[string]string{"a": addrA, "b": addrB}
	ll := llama.NewLoadLog()
	for _, s := range logLines(polNodes(g.split), ev.model, func(n string) string { return "RPC0[" + addr[n] + "]" }) {
		ll.Feed(s)
	}
	h.child("m").load = ll.Snapshot()
	h.healthy("m")
	gr := h.granted(w)
	polGive(h, -ev.gave)
	h.release(gr)
	in := h.inst("m")
	node := ev.node
	if node == "" {
		node = "a"
	}
	switch ev.end {
	case "normal":
		h.step(evUnload{profile: "m", force: true})
	case "crash":
		h.exitChild(in.iid, instance.ExitStatus{Code: 1})
		h.step(evViewChanged{})
	case "oom":
		ch := h.children[in.iid]
		ch.exit(instance.ExitStatus{Code: -1, Signal: "aborted"})
		delete(h.children, in.iid)
		h.step(evExited{iid: in.iid, status: <-ch.exitCh, workers: []WorkerReport{
			{IID: in.iid, Node: node, Exit: &agentproto.ExitInfo{Reason: agentproto.ExitOOMKill}}}})
	case "watchdog":
		h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: node, Addr: addr[string(node)],
			Exit: &agentproto.ExitInfo{Reason: agentproto.ExitWatchdog, Message: "MemAvailable fell below the floor"}}})
		h.step(evTick{})
	}
	polSettle(h, ev.gave)
	flushNeeds(h, g.st)
}

// polGive changes every node's free figure by d.
func polGive(h *harness, d int) {
	for _, id := range []core.NodeID{"a", "b"} {
		h.view.modify(id, func(n *core.Node) { n.FreeMiB += d })
	}
	h.viewChanged()
}

func polSettle(h *harness, gave int) {
	h.advance(time.Minute)
	polGive(h, gave)
	h.advance(time.Minute)
	h.viewChanged()
	if in := h.c.insts["m"]; in != nil {
		h.t.Fatalf("m still %s", in.state)
	}
	if in := h.c.insts["t"]; in != nil {
		h.t.Fatalf("t still %s", in.state)
	}
}

// ---- (b) the twin ----

// polTwinScript is the twin of m as a script: on each node the role's need
// is learned_needs of the node's stated figure (options stated_<node>),
// with the projection's buffers (buffers_<node>); the first node runs
// llama-server, a second runs a worker whose address the host's log names.
const polTwinScript = `
load("@llama//llama.star", "LOG_MATCH", "learned_needs", "load_log_on_ready", "log_placement", "peaks_in_use")

on_ready = load_log_on_ready

def plan(req, fleet):
    o = req.options
    e = engine("llama")
    nodes = o["nodes"].split(",")
    host = nodes[0]
    pl = log_placement([{"node": n, "endpoint": "", "buffers_mib": int(o["buffers_" + n])} for n in nodes], host)
    args = {"placement": pl}
    rows = {}
    for n in nodes:
        rows[n] = fleet.measured("twin-k", n, e)
    needs = learned_needs({n: int(o["stated_" + n]) for n in nodes}, rows, rows[host], args,
                          peaks_in_use({"fill_reserve_kib_per_token": int(o["fill_reserve_kib_per_token"])}))
    roles = []
    for n in nodes[1:]:
        roles.append(role(n, e, program = "serve", name = "w-" + n, args = ["--port", PORT, "--host", BIND],
                          needs = mem(device_mib = needs[n])))
    roles.append(role(host, e, program = "serve", name = "host", serves = True, args = ["--port", PORT], env = {"API_KEY": KEY},
                      needs = mem(device_mib = needs[host])))
    return plan(roles, api = "chat", log_match = LOG_MATCH, measure_key = "twin-k", reduce_args = args)
`

// withLlamaLib gives the test script host engine llama, builds b1 and b2,
// with the llama library.
func withLlamaLib(t *testing.T) {
	src, err := os.ReadFile(r5LibPath)
	if err != nil {
		t.Fatal(err)
	}
	old := testScriptHost.engines
	eng := maps.Clone(old)
	for _, b := range []string{"b1", "b2"} {
		eng["llama/"+b] = script.Engine{Name: "llama", Build: b, Runtime: agentproto.RuntimeProgram,
			Platforms: map[string][]string{"linux-x86_64": {"serve", "llama-server", "rpc-server"}}, Lib: map[string][]byte{"llama.star": src}}
	}
	testScriptHost.engines = eng
	t.Cleanup(func() { testScriptHost.engines = old })
}

type polTwin struct {
	t     *testing.T
	h     *harness
	st    *measure.Store
	split bool
}

func newPolTwin(t *testing.T, st *measure.Store, split bool, opts map[string]string, build string, restore bool) *polTwin {
	return newPolTwinFrom(t, st, split, opts, build, restore, polTwinScript)
}

func newPolTwinFrom(t *testing.T, st *measure.Store, split bool, opts map[string]string, build string, restore bool, src string) *polTwin {
	h, _ := scriptHarness(t)
	h.nodes(ps5("a", 2, 15000), ps5("b", 4, 15000))
	sv := h.c.view.(*scriptView)
	caps := []string{agentproto.CapGenericLaunch}
	for _, id := range []core.NodeID{"a", "b"} {
		sv.facts[id] = EngineNodeFacts{Name: string(id), Platform: "linux-x86_64", Capabilities: caps, MemAvailableMiB: 15000}
	}
	p := h.scripted("t", src)
	p.Options = maps.Clone(opts)
	p.Engines = map[string]string{"llama": build}
	p.TTL = ptrDur(0)
	h.cfg.Defaults.MinHold = 0
	if restore {
		h.c.restoreMeasures(st)
	}
	h.c.meas.persist = true
	h.viewChanged()
	return &polTwin{t: t, h: h, st: st, split: split}
}

func (w *polTwin) reserved() map[string]int {
	pl, err := w.plan()
	if err != nil {
		w.t.Fatalf("twin plan: %v", err)
	}
	out := map[string]int{}
	for _, r := range pl.Roles {
		out[r.Node] = int(r.Needs.DeviceMiB)
	}
	return out
}

// plan runs the twin's script on the fleet as it is now.
func (w *polTwin) plan() (script.Plan, error) {
	h := w.h
	p := h.cfg.Profiles["t"]
	return script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost, measures: h.c.measureSnapshot()}, script.Limits{})
}

// planErr is the twin's refusal now, nil when it plans.
func (w *polTwin) planErr() error {
	_, err := w.plan()
	return err
}

func (w *polTwin) load(ev polEvent) {
	h := w.h
	wt := h.request("t")
	workerAddr := "192.0.2.4:50101"
	if w.split {
		h.rolesUp(map[core.NodeID]string{"b": workerAddr})
	}
	f := h.lastGeneric().LogFilter
	if f == nil {
		w.t.Fatal("twin: no log filter")
	}
	for _, s := range logLines(polNodes(w.split), ev.model, func(n string) string {
		if n == "a" {
			return "Vulkan0"
		}
		return "RPC0[" + workerAddr + "]"
	}) {
		f.Feed(s)
	}
	h.healthy("t")
	gr := h.granted(wt)
	polGive(h, -ev.gave)
	h.release(gr)
	in := h.inst("t")
	node := ev.node
	if node == "" {
		node = "a"
	}
	kill := func(reason string) {
		if node == "a" {
			h.exitChild(in.iid, instance.ExitStatus{Code: -1, Signal: "KILL", Reason: reason + ": killed"})
			h.step(evViewChanged{})
			return
		}
		h.step(evWorkerReport{r: WorkerReport{IID: in.iid, Node: node, Role: "w-" + string(node), Addr: workerAddr,
			Exit: &agentproto.ExitInfo{Reason: reason, Message: "killed"}}})
		h.step(evTick{})
	}
	switch ev.end {
	case "normal":
		h.unloadNow("t")
	case "crash":
		h.exitChild(in.iid, instance.ExitStatus{Code: 1})
		h.step(evViewChanged{})
	case "oom":
		kill(agentproto.ExitOOMKill)
	case "watchdog":
		kill(agentproto.ExitWatchdog)
	}
	polSettle(h, ev.gave)
	applyMeasureOps(w.st, h.c.takeNeedOps(), h.c.log)
}

// ---- the sequences ----

func TestR5_PolicyMatchesGo(t *testing.T) {
	withLlamaLib(t)
	seqs := map[string][]polEvent{
		"first load":                {polLoad(7000, "normal")},
		"peak below the stated":     {polLoad(7000, "normal"), polLoad(7300, "normal")},
		"peak above the stated":     {polLoad(9500, "normal"), polLoad(8000, "normal")},
		"peak goes down later":      {polLoad(9800, "normal"), polLoad(9000, "normal"), polLoad(7000, "normal")},
		"abnormal ends only raise":  {polLoad(9000, "normal"), polLoad(9600, "crash"), polLoad(8000, "crash"), polLoad(8200, "normal")},
		"log above the projection":  {polLogged(6400, 6000, 7000), polLoad(7000, "normal"), polLogged(6400, 6400, 7000), polLogged(6000, 6000, 7000)},
		"log within the tolerance":  {polLogged(6050, 6000, 7000), polLogged(6400, 6000, 7000), polLogged(6420, 6000, 7000), polLogged(6050, 6000, 7000)},
		"log below the projection":  {polLogged(5500, 5600, 6500), polLoad(6500, "normal")},
		"an OOM kill":               {polLoad(9000, "normal"), polLoad(9000, "oom"), polLoad(8800, "normal")},
		"a watchdog kill":           {polLoad(9000, "normal"), polLoad(9000, "watchdog"), polLoad(8800, "normal")},
		"kills in a row":            {polLoad(9000, "normal"), polLoad(9000, "oom"), polLoad(9000, "oom"), polLoad(9000, "watchdog"), polLoad(9000, "oom"), polLoad(9000, "normal")},
		"a restart":                 {polLogged(6400, 6000, 9000), {what: "restart"}, polLoad(8000, "crash"), {what: "restart"}, polLoad(7000, "normal")},
		"a build change":            {polLogged(6400, 6000, 9000), {what: "build"}, polLoad(8500, "crash"), polLoad(7000, "normal")},
		"a kill on the worker node": {polLoad(9000, "normal"), {what: "load", gave: 9000, end: "oom", node: "b"}, {what: "load", gave: 9000, end: "watchdog", node: "b"}, polLoad(8000, "normal")},
	}
	names := make([]string, 0, len(seqs))
	for n := range seqs {
		names = append(names, n)
	}
	sort.Strings(names)
	var d struct {
		n     int
		diffs []string
	}
	peakUsed, marked := 0, 0
	for _, name := range names {
		for _, split := range []bool{false, true} {
			if strings.Contains(name, "worker node") && !split {
				continue
			}
			for _, reserve := range []bool{false, true} {
				where := fmt.Sprintf("%s / split %v / reserve %v", name, split, reserve)
				needDB := openNeedStore(t)
				mdb, err := bench.OpenStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { mdb.Close() })
				mst, err := measure.Open(mdb)
				if err != nil {
					t.Fatal(err)
				}
				goSide := newPolGo(t, needDB, split, reserve, polBuild1, false)
				start := goSide.reserved()
				opts := map[string]string{"nodes": strings.Join(polNodes(split), ","), "fill_reserve_kib_per_token": "0"}
				if reserve {
					opts["fill_reserve_kib_per_token"] = "8"
				}
				for _, n := range polNodes(split) {
					opts["stated_"+n] = fmt.Sprint(start[n])
					opts["buffers_"+n] = fmt.Sprint(int(polModel + polKV + polCompute))
				}
				twinBuild := "b1"
				twin := newPolTwin(t, mst, split, opts, twinBuild, false)
				compare := func(at string) {
					gr, tr := goSide.reserved(), twin.reserved()
					for _, n := range polNodes(split) {
						d.n++
						if gr[n] != tr[n] {
							d.diffs = append(d.diffs, fmt.Sprintf("%s, %s: node %s: go reserves %d, the twin %d", where, at, n, gr[n], tr[n]))
						}
						if gr[n] != start[n] {
							if gr[n] > start[n]+500 {
								peakUsed++
							} else {
								marked++
							}
						}
					}
				}
				compare("before any load")
				for i, ev := range seqs[name] {
					switch ev.what {
					case "load":
						goSide.load(ev)
						twin.load(ev)
					case "restart":
						goSide = newPolGo(t, needDB, split, reserve, goSide.build, true)
						twin = newPolTwin(t, mst, split, opts, twinBuild, true)
					case "build":
						goSide.setBuild(polBuild2)
						twinBuild = "b2"
						twin.h.editProfile("t", func(p *core.Profile) { p.Engines["llama"] = "b2" })
					}
					compare(fmt.Sprintf("after event %d (%s)", i+1, ev))
				}
			}
		}
	}
	t.Logf("%d comparisons, %d differences; a figure above the stated one in %d, a self-check change in %d", d.n, len(d.diffs), peakUsed, marked)
	for _, s := range d.diffs {
		t.Error(s)
	}
	if d.n < 150 || peakUsed < 20 || marked < 10 {
		t.Fatalf("%d comparisons (%d peaks used, %d self-check changes): the sequences shrank", d.n, peakUsed, marked)
	}
}
