package scheduler

import (
	"fmt"
	"hash/fnv"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The llama library's host choice against chooseHostAs (R7.3, first
// piece), on the plan path (no reservation gate): random fleets of
// shared-memory and discrete nodes, some whose agent cannot host, the
// scheduler's machine present or not and switched off or not, and
// automatic or forced placements of an auto-hosted profile (forced splits,
// max_nodes). The memory figures the choice is held to (the rows, the
// host's RAM, its weight reserve, a balanced split) are llama.cpp
// projections and reservation rules the library planner will compute; the
// library is given them here through fig, answered by the Go functions
// themselves, so what is compared is the choice: which node hosts, the
// placement and profile it runs, its room, and every reason.

// hostChoiceView is the harness's fake view with agent facts and the
// host_launch gate.
type hostChoiceView struct {
	*fakeView
	facts map[core.NodeID]EngineNodeFacts
	no    map[core.NodeID]string
}

func (v *hostChoiceView) EngineFacts(id core.NodeID) (EngineNodeFacts, bool) {
	f, ok := v.facts[id]
	return f, ok
}

func (v *hostChoiceView) CanHost(id core.NodeID) (bool, string) {
	if why, ok := v.no[id]; ok {
		return false, why
	}
	return true, ""
}

// hostChoiceCase is one random fleet, profile and placement.
type hostChoiceCase struct {
	h  *harness
	p  *core.Profile
	pl core.Placement
}

func newHostChoiceCase(t *testing.T, rng *rand.Rand, floor int) hostChoiceCase {
	h := newHarness(t)
	h.cfg.Defaults.Membership = config.MembershipAgents
	h.cfg.Defaults.WorkerProbeInterval = 0
	h.cfg.Defaults.AutoHost = rng.Intn(5) != 0
	// a script's free_ram_mib is MemAvailable less the watchdog floor, the Go
	// host choice reads MemAvailable itself (TestLibraryHostChoiceFloorGap)
	h.cfg.Defaults.WatchdogFloorMiB = floor
	h.c.agents = true
	v := &hostChoiceView{fakeView: h.view, facts: map[core.NodeID]EngineNodeFacts{}, no: map[core.NodeID]string{}}
	h.c.view = v
	var ns []core.Node
	for i := range 2 + rng.Intn(5) {
		id := fmt.Sprintf("n%d", i+1)
		var n core.Node
		if rng.Intn(2) == 0 {
			n = ps5(id, i+10, 4000+rng.Intn(11000))
		} else {
			n = laptop(id, 2000+rng.Intn(6000))
			n.Addr = fmt.Sprintf("192.0.2.%d:50052", i+10)
			n.SystemMiB = 32000
			n.MemAvailableMiB = []int{0, 3000, 9000, 20000}[rng.Intn(4)]
		}
		ns = append(ns, n)
		caps := []string{"generic_launch", "host_launch"}
		if rng.Intn(4) == 0 {
			caps = caps[:1]
			v.no[n.ID] = "its agent does not advertise host_launch"
		}
		v.facts[n.ID] = EngineNodeFacts{Name: n.Hostname, Platform: "linux-amd64", Capabilities: caps, MemAvailableMiB: int64(n.MemAvailableMiB)}
	}
	if rng.Intn(2) == 0 {
		ns = append(ns, hostNode(8000))
		if rng.Intn(3) == 0 {
			h.cfg.ExcludeNodes = []string{"host-1"}
		}
	}
	h.nodes(ns...)
	h.c.refreshView()
	var workers []core.Node
	for _, n := range ns {
		if !n.Local {
			workers = append(workers, n)
		}
	}
	rng.Shuffle(len(workers), func(i, j int) { workers[i], workers[j] = workers[j], workers[i] })
	p := h.llama("m", 3000+rng.Intn(25000), func(p *core.Profile) { p.TTL = ptrDur(0) })
	if rng.Intn(3) == 0 {
		// projections: the need an estimate, every layout projected by the
		// harness's oracle except a share of them (by key) whose projection
		// has not run yet, and some of those failed (not pending)
		h.cfg.Defaults.NodeMemoryProjection = config.ProjectionForced
		h.c.llamaBuild, h.c.servedBuild = projBuild, projBuild
		h.c.proj.bin, h.c.proj.build = "llama-fit-params", projBuild
		h.needs["m"] = NeedInfo{Need: placer.Estimated(p.NeedsMiB), FileBytes: projFileBytes}
		p.NeedsMiB = 0
		missing, failed := uint32(2+rng.Intn(5)), rng.Intn(2) == 0
		c := h.c
		c.proj.oracle = func(q *core.Profile, pl core.Placement, in projInput) *projRow {
			f := fnv.New32a()
			f.Write([]byte(in.key))
			if f.Sum32()%missing == 0 {
				if failed && f.Sum32()%(2*missing) == 0 {
					if c.proj.failed == nil {
						c.proj.failed = map[string]projFail{}
					}
					c.proj.failed[in.key] = projFail{}
				}
				return nil
			}
			return needOracle(c, q, pl, in)
		}
	}
	if rng.Intn(4) == 0 {
		p.HostWord = core.HostNode
	}
	k := 1 + rng.Intn(min(4, len(workers)))
	pl := core.Placement{}
	if rng.Intn(3) == 0 && len(workers) >= 2 && p.HostWord == "" {
		k = 2 + rng.Intn(min(3, len(workers))-1)
		for _, n := range workers[:k] {
			p.ForceNodes = append(p.ForceNodes, n.Hostname)
		}
		if rng.Intn(2) == 0 {
			for range k {
				p.TensorSplit = append(p.TensorSplit, 1+rng.Intn(9))
			}
			pl.TensorSplit = slices.Clone(p.TensorSplit)
		}
	}
	if rng.Intn(3) == 0 {
		p.MaxNodes = max(k-1+rng.Intn(3), 1) // below k: a placement over the cap
	}
	if len(ns) > len(workers) && rng.Intn(6) == 0 {
		local := ns[len(ns)-1]
		pl.Nodes = append(pl.Nodes, core.PlacedNode{ID: local.ID, Addr: local.Addr, Local: true, BudgetMiB: h.c.liveBudget(local.ID, local)})
		k--
	}
	for _, n := range workers[:max(k, 0)] {
		pl.Nodes = append(pl.Nodes, core.PlacedNode{ID: n.ID, Addr: n.Addr, BudgetMiB: h.c.liveBudget(n.ID, n)})
	}
	return hostChoiceCase{h: h, p: p, pl: pl}
}

// ---- Go values to and from the library's ----

func starList[T any](xs []T, f func(T) starlark.Value) *starlark.List {
	l := make([]starlark.Value, len(xs))
	for i, x := range xs {
		l[i] = f(x)
	}
	return starlark.NewList(l)
}

func starStr(s string) starlark.Value { return starlark.String(s) }
func starInt(n int) starlark.Value    { return starlark.MakeInt(n) }

func libProfileOf(p *core.Profile) *starlark.Dict {
	return starDict(map[string]any{"name": p.Name, "kind": string(p.Kind), "host": string(p.HostWord),
		"force_nodes": slices.Clone(p.ForceNodes), "tensor_split": slices.Clone(p.TensorSplit), "max_nodes": p.MaxNodes})
}

func libPlacementOf(pl core.Placement) *starlark.Dict {
	d := starlark.NewDict(5)
	_ = d.SetKey(starlark.String("nodes"), starList(pl.Nodes, func(n core.PlacedNode) starlark.Value {
		return starDict(map[string]any{"id": string(n.ID), "addr": "", "local": n.Local, "budget_mib": n.BudgetMiB, "split_mib": n.SplitMiB})
	}))
	_ = d.SetKey(starlark.String("tensor_split"), starList(pl.TensorSplit, starInt))
	_ = d.SetKey(starlark.String("host"), starlark.String(string(pl.Host)))
	_ = d.SetKey(starlark.String("host_reserve_mib"), starlark.MakeInt(pl.HostReserveMiB))
	_ = d.SetKey(starlark.String("host_device_first"), starlark.Bool(pl.HostDeviceFirst))
	return d
}

func libNodesOf(c *schedCore) *starlark.List {
	return starList(c.scriptNodes(), func(f script.NodeFacts) starlark.Value {
		return starlarkstruct.FromStringDict(starlark.String("node"), starlark.StringDict{
			"id": starlark.String(f.ID), "name": starlark.String(f.Name), "local": starlark.Bool(f.Local),
			"capabilities": starList(f.Capabilities, starStr), "shared_memory": starlark.Bool(f.SharedMemory),
			"free_device_mib": starlark.MakeInt64(f.FreeDeviceMiB), "free_ram_mib": starlark.MakeInt64(f.FreeRAMMiB),
			"held_by": starlark.String(f.HeldBy)})
	})
}

func dictGet(d starlark.Value, k string) starlark.Value {
	v, _, _ := d.(*starlark.Dict).Get(starlark.String(k))
	return v
}

func starStrings(v starlark.Value) []string {
	var out []string
	if l, ok := v.(*starlark.List); ok {
		for i := range l.Len() {
			s, _ := starlark.AsString(l.Index(i))
			out = append(out, s)
		}
	}
	return out
}

func starInts(v starlark.Value) []int {
	var out []int
	if l, ok := v.(*starlark.List); ok {
		for i := range l.Len() {
			n, _ := starlark.AsInt32(l.Index(i))
			out = append(out, n)
		}
	}
	return out
}

func starIntOf(v starlark.Value) int {
	n, _ := starlark.AsInt32(v)
	return n
}

// goProfileOf is the hosted copy the library made (hp), as a Go profile.
func goProfileOf(p *core.Profile, hp starlark.Value) *core.Profile {
	q := *p
	if s, _ := starlark.AsString(dictGet(hp, "host")); s == "node" {
		q.Host = core.HostNode
	}
	q.ForceNodes = starStrings(dictGet(hp, "force_nodes"))
	q.TensorSplit = starInts(dictGet(hp, "tensor_split"))
	if len(q.ForceNodes) == 0 {
		q.ForceNodes = nil
	}
	if len(q.TensorSplit) == 0 {
		q.TensorSplit = nil
	}
	return &q
}

// goPlacementOf is a placement the library made (q), as a Go placement.
func goPlacementOf(c *schedCore, q starlark.Value) core.Placement {
	var pl core.Placement
	l := dictGet(q, "nodes").(*starlark.List)
	for i := range l.Len() {
		d := l.Index(i)
		id, _ := starlark.AsString(dictGet(d, "id"))
		n, _ := c.node(core.NodeID(id))
		pl.Nodes = append(pl.Nodes, core.PlacedNode{ID: core.NodeID(id), Addr: n.Addr, Local: bool(dictGet(d, "local").(starlark.Bool)),
			BudgetMiB: starIntOf(dictGet(d, "budget_mib")), SplitMiB: starIntOf(dictGet(d, "split_mib"))})
	}
	pl.TensorSplit = starInts(dictGet(q, "tensor_split"))
	if len(pl.TensorSplit) == 0 {
		pl.TensorSplit = nil
	}
	host, _ := starlark.AsString(dictGet(q, "host"))
	pl.Host = core.NodeID(host)
	if v := dictGet(q, "host_reserve_mib"); v != nil {
		pl.HostReserveMiB = starIntOf(v)
	}
	if v := dictGet(q, "host_device_first"); v != nil {
		pl.HostDeviceFirst = bool(v.(starlark.Bool))
	}
	return pl
}

// libFig answers the library's fig callbacks with the Go functions.
func libFig(c *schedCore, p *core.Profile) starlark.Value {
	freed := map[string]bool{p.Name: true}
	fn := func(name string, f func(args starlark.Tuple) starlark.Value) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
			return f(args), nil
		})
	}
	rowsOf := func(gp *core.Profile, gq core.Placement) starlark.Value {
		rows, ok := c.memoryRows(gp, gq, freed)
		_, keyed := c.pendingKey(gp, gq)
		_, _, can := c.passStandIn(gq)
		d := starlark.NewDict(4)
		_ = d.SetKey(starlark.String("ok"), starlark.Bool(ok))
		_ = d.SetKey(starlark.String("pending"), starlark.Bool(c.projectionPending(gp, gq)))
		_ = d.SetKey(starlark.String("can_wait"), starlark.Bool(keyed && can))
		_ = d.SetKey(starlark.String("rows"), starList(rows, func(r PlanMemoryNode) starlark.Value {
			return starDict(map[string]any{"node": r.Node, "remains_mib": r.RemainsMiB, "host_overhead_mib": r.HostOverheadMiB,
				"host_overhead_source": r.HostOverheadSource, "free_now_mib": r.FreeNowMiB, "weights_mib": r.WeightsMiB, "context_mib": r.ContextMiB})
		}))
		return d
	}
	return starlarkstruct.FromStringDict(starlark.String("fig"), starlark.StringDict{
		"reserve": fn("reserve", func(a starlark.Tuple) starlark.Value {
			gp, gq := goProfileOf(p, a[0]), goPlacementOf(c, a[1])
			return starlark.MakeInt(c.hostOverhead(gp, gq, gq.Host) + c.outputLayerOn(gp, gq, gq.Host))
		}),
		"need": fn("need", func(a starlark.Tuple) starlark.Value {
			if info, err := c.need(p); err == nil {
				return starlark.MakeInt(info.Need.MiB)
			}
			return starlark.MakeInt(0)
		}),
		"rows": fn("rows", func(a starlark.Tuple) starlark.Value {
			return rowsOf(goProfileOf(p, a[0]), goPlacementOf(c, a[1]))
		}),
		"ram": fn("ram", func(a starlark.Tuple) starlark.Value {
			if n, ok := c.hostRAMNeed(goProfileOf(p, a[0]), goPlacementOf(c, a[1])); ok {
				return starlark.MakeInt(n)
			}
			return starlark.None
		}),
		"balanced": fn("balanced", func(a starlark.Tuple) starlark.Value {
			gp, gq := goProfileOf(p, a[0]), goPlacementOf(c, a[1])
			rows, ok := c.memoryRows(gp, gq, freed)
			if !ok {
				return starlark.None
			}
			if w, ok := c.balancedSplit(gp, gq, rows); ok {
				return starList(w, starInt)
			}
			return starlark.None
		}),
	})
}

// reasonsOf is why with its list of reasons sorted: Go reaches the nodes
// that could be added as the host in map order.
func reasonsOf(why string) string {
	if strings.Contains(why, "fewer stages not possible: ") || strings.Contains(why, "; not: ") || strings.Contains(why, " more") {
		// the fewest-stages notes nest the lists of each set tried, cut to
		// four reasons picked in Go's map order: every fragment, sorted,
		// and with a cut list only the sentence before it and the count
		for _, m := range []string{"; not: ", ": no host fits: ", "no placed node can host (", "no placed node can host: ", "; other hosts that fit: "} {
			why = strings.ReplaceAll(why, m, m+"; ")
		}
		why = strings.ReplaceAll(why, "); it keeps ", "; ); it keeps ")
		parts := strings.Split(why, "; ")
		if strings.Contains(why, " more") {
			return fmt.Sprintf("%s ... %d parts", parts[0], len(parts))
		}
		slices.Sort(parts)
		return strings.Join(parts, "; ")
	}
	for _, m := range []string{"no placed node can host (", "no placed node can host: ", "extra hosts can host: "} {
		i := strings.Index(why, m)
		if i < 0 {
			continue
		}
		head, list, tail := why[:i+len(m)], why[i+len(m):], ""
		if j := strings.LastIndex(list, "); it keeps "); j >= 0 {
			list, tail = list[:j], list[j:]
		}
		parts := strings.Split(list, "; ")
		slices.Sort(parts)
		return head + strings.Join(parts, "; ") + tail
	}
	return why
}

func TestLibraryHostChoiceMatchesGo(t *testing.T) {
	n := libHostChoiceDiff(t, "choose_host_as", 31, 1500, func(c *schedCore, p *core.Profile, pl core.Placement) hostChoice {
		return c.chooseHostAs(p, pl, false)
	})
	if n["placed"] == 0 || n["added"] == 0 || n["server"] == 0 || n["refused"] == 0 {
		t.Errorf("a branch of the choice is not reached: %v", n)
	}
}

// The whole plan-path choice (chooseHost): the fewest stages (R7.4) and
// max_nodes on the host choice, chooseHostWithinCap included.
func TestLibraryChooseHostMatchesGo(t *testing.T) {
	n := libHostChoiceDiff(t, "choose_host", 37, 2500, func(c *schedCore, p *core.Profile, pl core.Placement) hostChoice {
		return c.chooseHost(p, pl, false)
	})
	if n["fewest"] == 0 || n["same_stages"] == 0 || n["no_fewer"] == 0 || n["capped"] == 0 || n["within_cap"] == 0 {
		t.Errorf("a branch of the choice is not reached: %v", n)
	}
}

// libHostChoiceDiff runs the library's fn against goFn on cases random
// cases and counts the branches reached.
func libHostChoiceDiff(t *testing.T, fn string, seed int64, cases int, goFn func(*schedCore, *core.Profile, core.Placement) hostChoice) map[string]int {
	g, th := llamaLib(t)
	rng := rand.New(rand.NewSource(seed))
	n := map[string]int{}
	for i := range cases {
		k := newHostChoiceCase(t, rng, 0)
		c := k.h.c
		want := goFn(c, k.p, k.pl)
		cl := starDict(map[string]any{"agents": c.agents, "auto_host": c.cfg.Defaults.AutoHost, "server_off": c.serverOff(), "server_name": c.serverName()})
		v, err := starlark.Call(th, g[fn], starlark.Tuple{libProfileOf(k.p), cl, libPlacementOf(k.pl), libNodesOf(c), libFig(c, k.p)}, nil)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		node, _ := starlark.AsString(dictGet(v, "node"))
		why, _ := starlark.AsString(dictGet(v, "why"))
		ref, _ := starlark.AsString(dictGet(v, "refused"))
		gotPl, gotProf := goPlacementOf(c, dictGet(v, "pl")), goProfileOf(k.p, dictGet(v, "prof"))
		wantPl := want.pl
		if want.node == "" {
			wantPl.HostReserveMiB = 0 // the library's copy of pl carries no reserve when nothing hosts
			gotPl.HostReserveMiB = 0
		}
		diff := []string{}
		if node != string(want.node) {
			diff = append(diff, fmt.Sprintf("node %q, go %q", node, want.node))
		}
		if reasonsOf(ref) != reasonsOf(want.refused) {
			diff = append(diff, fmt.Sprintf("refused %q, go %q", ref, want.refused))
		}
		if want.refused == "" && reasonsOf(why) != reasonsOf(want.why) {
			diff = append(diff, fmt.Sprintf("why %q, go %q", why, want.why))
		}
		if want.node != "" {
			if starIntOf(dictGet(v, "room")) != want.room || starIntOf(dictGet(v, "overhead")) != want.overhead {
				diff = append(diff, fmt.Sprintf("room %v/%v, go %d/%d", dictGet(v, "room"), dictGet(v, "overhead"), want.room, want.overhead))
			}
			if fmt.Sprint(gotPl) != fmt.Sprint(wantPl) {
				diff = append(diff, fmt.Sprintf("placement %+v, go %+v", gotPl, wantPl))
			}
			if gotProf.Host != want.prof.Host || !slices.Equal(gotProf.ForceNodes, want.prof.ForceNodes) || !slices.Equal(gotProf.TensorSplit, want.prof.TensorSplit) ||
				starIntOf(dictGet(dictGet(v, "prof"), "max_nodes")) != want.prof.MaxNodes {
				diff = append(diff, fmt.Sprintf("profile %v %v %v, go %v %v %v max_nodes %d", gotProf.Host, gotProf.ForceNodes, gotProf.TensorSplit, want.prof.Host, want.prof.ForceNodes, want.prof.TensorSplit, want.prof.MaxNodes))
			}
		}
		if len(diff) > 0 {
			t.Errorf("case %d (profile %+v, placement %+v): %s", i, *k.p, k.pl, strings.Join(diff, "; "))
		}
		n["compared"]++
		if strings.Contains(want.refused, "waiting for llama.cpp's projection") {
			n["projection_wait"]++
		}
		if strings.Contains(want.why+want.refused, "need unknown") || strings.Contains(want.why+want.refused, "memory need is not known") {
			n["need_unknown"]++
		}
		switch {
		case strings.HasPrefix(want.refused, "max_nodes: "):
			n["capped"]++
		case want.refused != "":
			n["refused"]++
		case want.node == "":
			n["server"]++
		case !slices.ContainsFunc(k.pl.Nodes, func(n core.PlacedNode) bool { return n.ID == want.node }):
			n["added"]++
		default:
			n["placed"]++
		}
		switch {
		case strings.Contains(want.why, "the fewest stages that fit"):
			n["fewest"]++
		case strings.Contains(want.why, "as many stages as the placed set"):
			n["same_stages"]++
		case strings.Contains(want.why, "fewer stages not possible"):
			n["no_fewer"]++
		}
		if k.p.MaxNodes > 0 && want.refused == "" && want.node != "" && !slices.ContainsFunc(k.pl.Nodes, func(n core.PlacedNode) bool { return n.ID == want.node }) && len(want.pl.Nodes) == k.p.MaxNodes {
			n["within_cap"]++
		}
	}
	t.Logf("%s: %v", fn, n)
	return n
}
