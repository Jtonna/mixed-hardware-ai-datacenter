package main

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Group twins: profiles/group-split.star for an automatic placement or a
// forced split. The twin copies the shape of the Go plan (how many nodes,
// each part's share and need, the host's kind) and leaves the choice of the
// workers' nodes to the load: any free nodes of their platform. So its
// checks compare parts, never the ids of the group's nodes.

// maxGroupNodes is how many nodes of the group a group twin takes at most; a
// named host that is not of the group is not counted. A profile that needs
// more stays kind: llama: its shape is its owner's to decide.
const maxGroupNodes = 5

// NodeFact is what a group twin's checks read of a node (GET /api/nodes).
type NodeFact struct {
	Platform string
	Device   string // its first device's name, as its agent reports it
	Shared   bool   // that device's memory is system memory
	Hosts    bool   // its agent can host llama-server
	HostLast bool   // its agent can name its own device last
}

// NodeFacts is GET /api/nodes, by node id.
func (c *Client) NodeFacts(ctx context.Context) (map[string]NodeFact, error) {
	var v struct {
		Nodes []struct {
			ID           string   `json:"id"`
			Platform     string   `json:"platform"`
			Capabilities []string `json:"capabilities"`
			Devices      []struct {
				Name   string `json:"name"`
				Shared bool   `json:"shares_system_memory"`
			} `json:"devices"`
		} `json:"nodes"`
	}
	if err := c.Do(ctx, "GET", "/api/nodes", nil, nil, nil, &v); err != nil {
		return nil, fmt.Errorf("the nodes: %w", err)
	}
	out := map[string]NodeFact{}
	for _, n := range v.Nodes {
		f := NodeFact{Platform: n.Platform, Hosts: slices.Contains(n.Capabilities, agentproto.CapHostLaunch),
			HostLast: slices.Contains(n.Capabilities, agentproto.CapHostDeviceLast)}
		if len(n.Devices) > 0 {
			f.Device, f.Shared = n.Devices[0].Name, n.Devices[0].Shared
		}
		out[n.ID] = f
	}
	return out, nil
}

// ProjRun is one kept run of llama.cpp's memory projection (GET /api/needs,
// projection.projections): the command line it ran with, and each device's
// figures in the order of that line's --device.
type ProjRun struct {
	MeasuredAt string       `json:"measured_at"`
	Argv       []string     `json:"argv"`
	Devices    []ProjDevice `json:"devices"`
	// The host process's own memory; HostLazy is the part of HostModel read
	// on demand from the mapped file.
	HostModel   int64 `json:"host_model_mib"`
	HostLazy    int64 `json:"host_lazy_mib"`
	HostCompute int64 `json:"host_compute_mib"`
	HostOutput  int64 `json:"host_output_mib"`
	// SelfCheck is set when a load's log disagreed with the run: plans then
	// show its figures instead of Devices'.
	SelfCheck *struct {
		Devices []ProjDevice `json:"devices"`
	} `json:"self_check"`
}

// ProjDevice is one device of a ProjRun.
type ProjDevice struct {
	Model   int64 `json:"model_mib"`
	Context int64 `json:"context_mib"`
	Compute int64 `json:"compute_mib"`
}

// ProjRuns is GET /api/needs' projection runs.
func (c *Client) ProjRuns(ctx context.Context) ([]ProjRun, error) {
	var v struct {
		Projection struct {
			Projections []ProjRun `json:"projections"`
		} `json:"projection"`
	}
	if err := c.Do(ctx, "GET", "/api/needs", nil, nil, nil, &v); err != nil {
		return nil, fmt.Errorf("the memory projections: %w", err)
	}
	return v.Projection.Projections, nil
}

// groupFacts are the nodes' facts and the projection runs a group twin of p
// is made or checked with. Read them after p's plan: a run is found by the
// time the plan names. The nodes are nil for a profile forced to a single
// node. The runs are read for an automatic placement over several nodes
// (its split) and for a host with memory of its own (hostRAM).
func groupFacts(ctx context.Context, c *Client, p, plan map[string]any) (nodes map[string]NodeFact, runs []ProjRun, err error) {
	fn := len(list(p["force_nodes"]))
	if fn == 1 {
		return nil, nil, nil
	}
	if nodes, err = c.NodeFacts(ctx); err != nil {
		return nil, nil, err
	}
	if auto := fn == 0 && len(list(obj(plan["memory"])["nodes"])) > 1; !auto && !choosesHostRAM(p, plan, nodes) {
		return nodes, nil, nil
	}
	runs, err = c.ProjRuns(ctx)
	return nodes, runs, err
}

// isGroupSplit: src is this tool's group-split.star, but for the values of
// its CL table. The checks that a group twin passes by its script (needs
// that follow peaks) hold for that text only.
func isGroupSplit(src string) bool {
	a, ok := withoutTable(src)
	b, _ := withoutTable(profiles.GroupSplit)
	return ok && a == b
}

func withoutTable(src string) (string, bool) {
	head, rest, ok := strings.Cut(src, "\nCL = {\n")
	_, tail, end := strings.Cut(rest, "\n}\n")
	return head + "\nCL = {}\n" + tail, ok && end
}

// groupIn is the shape a group twin copies from the Go plan.
type groupIn struct {
	host      string // the node the plan hosts on
	fromGroup bool   // the host is one of the group too
	platform  string // the group's
	shared    bool   // the group's device memory is system memory
	nodes     []string
	weights   []int64
	needs     []int64
}

// placeKind says which twin p gets on the Go plan: a group twin (g), a
// twin of one named node (single), or neither, for a forced split that
// split.star may still express. own, when given, are the weights of an
// automatic placement in place of Go's split.
func placeKind(p, plan map[string]any, nodes map[string]NodeFact, runs []ProjRun, own []int64) (g *groupIn, single string, err error) {
	fn, rows := list(p["force_nodes"]), list(obj(plan["memory"])["nodes"])
	if len(fn) == 1 {
		return nil, "", nil
	}
	n := max(len(fn), len(rows)) // of the group
	if h, ok := nodes[str(plan["host_node"])]; ok && !h.Shared {
		n-- // a host with its own GPU is named (below)
	}
	if n > maxGroupNodes {
		return nil, "", refuse("it takes %d nodes of a group: a profile that needs more than %d stays kind: llama until its owner decides on a smaller shape", n, maxGroupNodes)
	}
	if str(p["host"]) == "server" {
		return nil, "", refuse("host server: llama-server runs on the scheduler's machine, where no twin puts it: name a node as the host in the profile (host: node, the host first in force_nodes), or keep it kind: llama")
	}
	// a forced split over workers of different platforms, or not placed on
	// all its nodes, is not a group's: the rules of split.star speak about it
	if len(fn) > 0 {
		platforms := map[string]bool{}
		for _, r := range rows[min(1, len(rows)):] {
			platforms[nodes[str(obj(r)["id"])].Platform] = true
		}
		if len(rows) != len(fn) || len(platforms) != 1 {
			return nil, "", nil
		}
	}

	if a := str(plan["action"]); a != "start" {
		return nil, "", refuse("the Go plan says %q, not start: make the twin while the profile could start (%s)", a, str(plan["reason"]))
	}
	host := str(plan["host_node"])
	if host == "" {
		return nil, "", refuse("the Go plan hosts on the scheduler's machine, where no twin puts llama-server: name a node as the host in the profile (host: node, the host first in force_nodes), or keep it kind: llama")
	}
	var ids []string
	weights := own
	if len(own) > 0 && len(fn) == 0 {
		if ids, err = goNodes(plan); err == nil && len(ids) != len(own) {
			err = refuse("the Go plan uses %d nodes now, the twin %d", len(ids), len(own))
		}
	} else {
		ids, weights, err = goParts(p, plan, runs)
	}
	if err != nil {
		return nil, "", err
	}
	for _, id := range ids {
		if f, ok := nodes[id]; !ok || f.Platform == "" || f.Device == "" {
			return nil, "", refuse("the platform or the device of node %s is not known (GET /api/nodes)", id)
		}
	}
	hf := nodes[host]
	if !hf.Hosts {
		return nil, "", refuse("the agent of node %s does not say that it can host (%s)", host, agentproto.CapHostLaunch)
	}
	if len(ids) == 1 {
		if !hf.Shared {
			return nil, host, nil // a machine with its own GPU is named, never one of a group
		}
		g = &groupIn{host: host, fromGroup: true, platform: hf.Platform, shared: true}
	} else {
		w := nodes[ids[1]]
		for _, id := range ids[2:] {
			if f := nodes[id]; f.Platform != w.Platform || f.Shared != w.Shared {
				return nil, "", refuse("the Go plan's workers %v are not of one kind (platform, shared memory): no group holds them", ids[1:])
			}
		}
		g = &groupIn{host: host, fromGroup: hf.Shared && w.Shared && hf.Platform == w.Platform, platform: w.Platform, shared: w.Shared}
	}
	g.nodes, g.weights = ids, weights
	return g, "", nil
}

// options completes g from the plan and returns the twin's options that
// stand for the placement.
func (g *groupIn) options(name string, willTake map[string]int64, nLayer int64) (map[string]any, []string, error) {
	for _, id := range g.nodes {
		g.needs = append(g.needs, willTake[id])
	}
	o := map[string]any{"group_platform": g.platform, "group_shared_memory": g.shared, "workers": len(g.nodes) - 1}
	var notes []string
	if g.fromGroup {
		o["host_from_group"] = true
		notes = append(notes, fmt.Sprintf("every part runs on any free node of platform %s, the host's too; the Go plan had %s", g.platform, strings.Join(g.nodes, ", ")))
	} else {
		o["host"] = g.host
		notes = append(notes, fmt.Sprintf("the host stays %s, the workers run on any free nodes of platform %s; the Go plan had %s", g.host, g.platform, strings.Join(g.nodes[1:], ", ")))
	}
	var total int64
	for i := range g.nodes {
		o[fmt.Sprintf("weight_%d", i+1)] = g.weights[i]
		o[fmt.Sprintf("device_mib_%d", i+1)] = g.needs[i]
		total += g.weights[i]
	}
	switch {
	case nLayer >= 0:
		o["n_layer"] = nLayer
	case 2*g.weights[0] > total:
		o["n_layer"] = int64(0)
		notes = append(notes, "n_layer 0: the host's share is above one half, so the device order needs no layer count")
	default:
		return nil, nil, refuse("n_layer: the host's share %d/%d is at most one half, so the device order depends on the model's layer count, which no allowed route gives: pass --n-layer %s=<GGUF block_count>", g.weights[0], total, name)
	}
	return o, append(notes, "the shape is the Go plan's at make time (nodes, shares, will_take per part), a snapshot: twin plan compares it again before the swap"), nil
}

// goNodes are the nodes of a Go plan's memory rows, the host first.
func goNodes(plan map[string]any) (ids []string, err error) {
	for _, n := range list(obj(plan["memory"])["nodes"]) {
		ids = append(ids, str(obj(n)["id"]))
	}
	if len(ids) == 0 {
		return nil, refuse("the Go plan has no memory rows: its nodes and needs are not known yet")
	}
	if host := str(plan["host_node"]); ids[0] != host {
		return nil, refuse("the Go plan's host %s is not the first of its memory rows (%v)", host, ids)
	}
	return ids, nil
}

// goParts are the nodes and split weights a load of the kind: llama profile
// p gets by its plan, the host first. The nodes are the plan's memory rows:
// its placement is the placer's answer from before the host is chosen, so
// the host may stand anywhere in it or be missing, and the count may differ.
// The plan of a kind: llama profile carries no shares. Of a forced split
// they are the profile's tensor_split, the host's weight moved to the front
// with its node (the scheduler's hostedCopy). Of an automatic one they are
// the split of the projection run the plan's needs come from (planRun).
func goParts(p, plan map[string]any, runs []ProjRun) (ids []string, weights []int64, err error) {
	if ids, err = goNodes(plan); err != nil {
		return nil, nil, err
	}
	host := ids[0]
	if len(ids) == 1 {
		return ids, []int64{1}, nil
	}
	fn, ts := list(p["force_nodes"]), list(p["tensor_split"])
	if len(fn) == 0 {
		_, weights, err := planRun(p, plan, runs)
		if err != nil {
			return nil, nil, err
		}
		return ids, weights, nil
	}
	if len(ts) != len(fn) {
		return nil, nil, refuse("tensor_split has %d weights for %d forced nodes: without one weight per node Go splits by budgets or the steady split, live state that no plan gives", len(ts), len(fn))
	}
	var forced []string
	var total int64
	for i, f := range fn {
		w, ok := num(ts[i])
		if !ok || w < 0 {
			return nil, nil, refuse("tensor_split[%d] %v is not a whole number of 0 or more", i, ts[i])
		}
		total += w
		if str(f) == host {
			forced, weights = slices.Insert(forced, 0, host), slices.Insert(weights, 0, w)
		} else {
			forced, weights = append(forced, str(f)), append(weights, w)
		}
	}
	if total == 0 {
		return nil, nil, refuse("tensor_split adds up to 0")
	}
	if !slices.Equal(forced, ids) {
		return nil, nil, refuse("the Go plan's nodes %v are not the forced nodes, the host first (%v)", ids, forced)
	}
	return ids, weights, nil
}

// planRun is the projection run whose time the plan names, and the weights
// of its --tensor-split in the order of the plan's memory rows. The run must be of p's model and context and have
// the rows' figures, device by device; anything else is refused, since
// weights that are not the split the needs were projected on could put more
// layers on a node than its need covers.
func planRun(p, plan map[string]any, runs []ProjRun) (*ProjRun, []int64, error) {
	m := obj(plan["memory"])
	at, state := str(obj(m["projection"])["measured_at"]), str(obj(m["projection"])["state"])
	if state != "used" || at == "" {
		return nil, nil, refuse("the plan names no projection run (state %q): neither the split of an automatic placement nor the host process's memory is known", state)
	}
	i := slices.IndexFunc(runs, func(r ProjRun) bool { return r.MeasuredAt == at })
	if i < 0 {
		return nil, nil, refuse("GET /api/needs has no projection run of %s, which the plan's needs come from", at)
	}
	run := runs[i]
	arg := func(flag string) string {
		if j := slices.Index(run.Argv, flag); j >= 0 && j+1 < len(run.Argv) {
			return run.Argv[j+1]
		}
		return ""
	}
	if ctx, _ := num(plan["ctx"]); arg("--model") != str(p["model"]) || arg("--ctx-size") != fmt.Sprint(ctx) {
		return nil, nil, refuse("the projection run of %s is of %s at ctx %s, not of the plan's %s at ctx %d", at, arg("--model"), arg("--ctx-size"), str(p["model"]), ctx)
	}
	devices := run.Devices
	if run.SelfCheck != nil {
		devices = run.SelfCheck.Devices
	}
	split, rows := strings.Split(arg("--tensor-split"), ","), list(m["nodes"])
	if len(rows) == 1 {
		split = []string{"1"}
	}
	if len(split) != len(rows) || len(devices) != len(rows) {
		return nil, nil, refuse("the projection run of %s has %d weights and %d devices for the plan's %d nodes", at, len(split), len(devices), len(rows))
	}
	// The devices are in the order of the command line: the host's last, or
	// first when its agent cannot name it last. The run's node names say
	// nothing: a run is kept by the kinds of its devices, so it may have
	// been made on other nodes of those kinds.
	last := make([]int64, len(rows))
	first := make([]int64, len(rows))
	var total int64
	for j := range split {
		w, err := strconv.ParseInt(split[j], 10, 64)
		if err != nil || w < 0 {
			return nil, nil, refuse("the projection run of %s has the split %s: not whole numbers of 0 or more", at, arg("--tensor-split"))
		}
		last[(j+1)%len(rows)], first[j], total = w, w, total+w
	}
	if total == 0 {
		return nil, nil, refuse("the projection run of %s has a split that adds up to 0", at)
	}
	fits := func(shift int) bool { // rows[i] has the figures of devices[i-shift]
		for i := range rows {
			r, d := obj(rows[i]), devices[(i+len(rows)-shift)%len(rows)]
			model, _ := num(r["projected_model_mib"])
			context, _ := num(r["projected_context_mib"])
			compute, _ := num(r["projected_compute_mib"])
			if model <= 0 || d.Model != model || d.Context != context || d.Compute != compute {
				return false
			}
		}
		return true
	}
	hostLast, hostFirst := fits(1), fits(0)
	switch {
	case hostLast && hostFirst && !slices.Equal(last, first):
		return nil, nil, refuse("the projection run of %s fits the plan with its host's device first and last: which weight is whose is not known", at)
	case hostLast:
		return &run, last, nil
	case hostFirst:
		return &run, first, nil
	}
	return nil, nil, refuse("the projection run of %s has other figures (model, context, compute per device) than the plan's memory rows", at)
}

// hostReserveMiB is the system RAM Go keeps free on a host with memory of
// its own, for checkpoints and the prompt cache (the scheduler's
// hostReserveMiB; TestHostReserveOfTheTwinTool holds the copy).
const hostReserveMiB = 4096

// choosesHostRAM: Go chooses p's host when it loads and the plan's host has
// device memory of its own, so Go lets it host only with room in its system
// RAM (chooseHostAs). That figure is in no memory row.
func choosesHostRAM(p, plan map[string]any, nodes map[string]NodeFact) bool {
	f, ok := nodes[str(plan["host_node"])]
	return ok && !f.Shared && (str(p["host"]) != "node" || len(list(p["force_nodes"])) == 0)
}

// hostRAM is the system RAM Go wants free on the host before it lets it
// host p (hostRAMNeed and hostReserveMiB): the host process's projected
// buffers, the part read from the mapped file charged at most
// host_lazy_resident_mib, host_overhead_mib and the reserve. 0 when Go
// checks none (choosesHostRAM). whole is false when the run cannot say it
// all: a draft's buffers, or a context kept in host memory, are Go's to see
// but in no route. The lazy part is charged whole for any argument that may
// change how the file is read.
func hostRAM(p, plan, settings map[string]any, nodes map[string]NodeFact, runs []ProjRun) (mib int64, whole bool, err error) {
	if !choosesHostRAM(p, plan, nodes) {
		return 0, true, nil
	}
	run, _, err := planRun(p, plan, runs)
	if err != nil {
		return 0, false, err
	}
	overhead, ok1 := num(settings["host_overhead_mib"])
	resident, ok2 := num(settings["host_lazy_resident_mib"])
	noMmap, ok3 := settings["host_no_mmap"].(bool)
	if !ok1 || !ok2 || !ok3 {
		return 0, false, refuse("the settings host_overhead_mib, host_lazy_resident_mib and host_no_mmap are not all there: the RAM Go wants on the host is not known")
	}
	lazy, whole := !noMmap, true
	args := list(p["extra_args"])
	for i, a := range args {
		name, val, eq := strings.Cut(str(a), "=")
		if !eq && i+1 < len(args) {
			val = str(args[i+1])
		}
		switch name {
		case "--no-mmap", "-lm", "--load-mode", "-lzm", "--lazy-mode":
			lazy = false
		case "-nkvo", "--no-kv-offload":
			whole = false
		case "--spec-type":
			whole = whole && !strings.Contains(val, "draft")
		}
	}
	charged := run.HostLazy
	if lazy {
		charged = min(charged, max(resident, 0))
	}
	return run.HostModel - run.HostLazy + charged + run.HostCompute + run.HostOutput + max(overhead, 0) + hostReserveMiB, whole, nil
}

// statedRAM is the host RAM a twin of p states: Go's (hostRAM), or the
// operator's --host-ram when that is more. A figure that cannot be known
// whole needs the operator's.
func statedRAM(name string, p, plan, settings map[string]any, in MakeIn) (int64, []string, error) {
	mib, whole, err := hostRAM(p, plan, settings, in.Nodes, in.Runs)
	switch {
	case err != nil:
		return 0, nil, err
	case mib == 0 && in.HostRAM > 0:
		return 0, nil, refuse("--host-ram: Go checks no host RAM for this profile's plan (host %s)", str(plan["host_node"]))
	case mib == 0:
		return 0, nil, nil
	case !whole && in.HostRAM < mib:
		return 0, nil, refuse("host RAM: Go wants %d MiB free on %s, and more for the draft or the context kept in host memory, which no route gives: pass --host-ram %s=<MiB>, at least that", mib, str(plan["host_node"]), name)
	case in.HostRAM > mib:
		return in.HostRAM, []string{fmt.Sprintf("host RAM %d MiB as given (--host-ram, or the twin's own); what is known of Go's figure is %d", in.HostRAM, mib)}, nil
	}
	return mib, []string{fmt.Sprintf("host RAM %d MiB on %s, as Go wants free there before it hosts", mib, str(plan["host_node"]))}, nil
}

// checkRAM compares a part's stated host RAM with Go's, want. More than
// Go's is allowed and noted.
func checkRAM(pc *PlanCompare, check func(string, any, any), field string, want, got int64) {
	if want > 0 && got > want {
		pc.Notes = append(pc.Notes, fmt.Sprintf("%s: the twin states %d, %d more than what is known of Go's", field, got, got-want))
		got = want
	}
	check(field, want, got)
}

// shareNote says what a group twin's comparison leaves out.
const shareNote = "split shares not compared: plan parity not required (owner's rule); the model's live test is the proof"

// reservedMore marks the note of a part whose twin reserves more than it
// states (a peak of the group). plan and swap print it: it only goes up, so
// it stands, but nothing bounds it.
const reservedMore = ": the twin reserves "

// compareGroupPlans is comparePlans for a group twin: part by part, the
// host's kind and the workers' platform instead of their node ids. A part
// may be reserved more than Go's (the group's highest peak), never less.
//
// How the layers are split is not compared: the weights came from Go's split
// when the twin was made, and the model's live test is their proof
// (shareNote).
func compareGroupPlans(name string, gp, tp, twinOpts map[string]any, nodes map[string]NodeFact, hostRAM int64) PlanCompare {
	pc := PlanCompare{Profile: name, Go: name, Twin: name + TwinSuffix, Differences: []PlanDiff{}}
	check := func(field string, g, t any) {
		pc.Compared++
		if fmt.Sprint(g) != fmt.Sprint(t) {
			pc.Differences = append(pc.Differences, PlanDiff{field, g, t})
		}
	}
	checkStarts(check, gp, tp)
	gn, err := goNodes(gp)
	if err != nil {
		pc.Differences = append(pc.Differences, PlanDiff{"Go's nodes", err.Error(), "not compared"})
	}
	pc.NotCompared = shareNote
	roles := list(obj(tp["script"])["roles"])
	check("parts (nodes)", len(gn), len(roles))
	check("parts (the twin's workers option and its host)", len(gn), wholeOr(twinOpts["workers"], -1)+1)
	weights, _ := twinWeights(twinOpts)
	check("shares (one weight per part)", len(gn), len(weights))

	willTake := map[string]int64{}
	for _, n := range list(obj(gp["memory"])["nodes"]) {
		willTake[str(obj(n)["id"])], _ = num(obj(n)["will_take_mib"])
	}
	used := map[string]bool{}
	fromGroup := fmt.Sprint(twinOpts["host_from_group"]) == "true"
	for i := 0; i < len(gn) && i < len(roles); i++ {
		g, r := gn[i], obj(roles[i])
		t := str(r["node"])
		f := fmt.Sprintf("part %d", i+1)
		role := "w" + strconv.Itoa(i)
		if i == 0 {
			role = "host"
			check("host_node is part 1 (twin)", str(tp["host_node"]), t)
			if !fromGroup {
				check(f+": the named host", g, t)
			}
		}
		check(f+": role", role, str(r["name"]))
		check(f+": serves", i == 0, r["serves"] == true)
		check(f+": the node is used once", false, used[t])
		used[t] = true
		check(f+": platform", known(nodes[g].Platform), nodes[t].Platform)
		check(f+": shared memory", nodes[g].Shared, nodes[t].Shared)
		if i > 0 || fromGroup {
			check(f+": platform (the group's)", known(nodes[g].Platform), str(twinOpts["group_platform"]))
		}

		dev, _ := num(r["device_mib"])
		ram, _ := num(r["ram_mib"])
		stated := wholeOr(twinOpts[fmt.Sprintf("device_mib_%d", i+1)], 0)
		check(f+": need (device MiB, the twin's option)", willTake[g], stated)
		if dev > stated {
			pc.Notes = append(pc.Notes, fmt.Sprintf("%s%s%d MiB, %d more than the stated need of %d: a peak seen on a node of the group", f, reservedMore, dev, dev-stated, stated))
			dev = stated
		}
		check(f+": need (device MiB, the twin's plan; more is allowed)", stated, dev)
		var want int64
		if i == 0 {
			want = hostRAM
		}
		checkRAM(&pc, check, f+": need (host RAM MiB)", want, ram)
	}
	checkPin(&pc, check, tp)
	pc.Equal = len(pc.Differences) == 0
	return pc
}

// known is a platform to compare with, never equal to a missing one.
func known(platform string) string {
	if platform == "" {
		return "(a known platform)"
	}
	return platform
}

func wholeOr(v any, or int64) int64 {
	if s, ok := v.(string); ok { // stored options are text
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return or
		}
		return n
	}
	if n, ok := num(v); ok {
		return n
	}
	return or
}

// goGroupLaunch is Go's launch of the llama profile p on a plan's nodes
// (the host first) with shares, in a script plan's placeholders: the
// scheduler's own host spec (scheduler.HostSpecFor) written as the agent
// writes it (internal/agent/launch, manager.go), and an rpc-server per
// worker. TestGoGroupLaunchIsTheAgents holds it to the real agent.
func goGroupLaunch(p map[string]any, ctx int64, settings map[string]any, weights []int64, host NodeFact, nLayer int64) (roles [][]string, env map[string]string, err error) {
	// goLaunch reads the settings strictly and gives the arguments that do
	// not depend on the split
	args, env, err := goLaunch(p, ctx, settings)
	if err != nil {
		return nil, nil, err
	}
	if len(weights) < 2 {
		return [][]string{args}, env, nil
	}
	first, ok := settings["host_device_first"].(bool)
	if !ok {
		return nil, nil, fmt.Errorf("the setting host_device_first is not true or false (%v)", settings["host_device_first"])
	}
	cfg := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
	cfg.Defaults.HostDeviceFirst = first
	cp := core.Profile{Name: "p", Kind: core.KindLlama, Model: str(p["model"]), Ctx: int(ctx)}
	pl := core.Placement{Host: "host"}
	for i, w := range weights {
		id, addr := core.NodeID("host"), "{addr:host}"
		if i > 0 {
			id = core.NodeID(fmt.Sprintf("w%d", i))
			addr = fmt.Sprintf("{addr:%s}", id)
		}
		pl.Nodes, pl.TensorSplit = append(pl.Nodes, core.PlacedNode{ID: id, Addr: addr}), append(pl.TensorSplit, int(w))
	}
	facts := scheduler.HostSpecFacts{CanHostDeviceLast: func(core.NodeID) bool { return host.HostLast }}
	if nLayer > 0 {
		facts.OutputLayer = func(*core.Profile) (scheduler.OutputLayer, error) {
			return scheduler.OutputLayer{Layers: int(nLayer)}, nil
		}
	}
	spec := scheduler.HostSpecFor(cfg, cp, pl, facts)
	var devs, ts []string
	for i := range spec.Workers {
		devs = append(devs, fmt.Sprintf("RPC%d", i))
	}
	for _, f := range spec.TensorSplit { // the host's first
		ts = append(ts, strconv.FormatFloat(f, 'f', -1, 64))
	}
	if spec.HostDeviceLast {
		devs, ts = append(devs, host.Device), append(ts[1:], ts[0])
	} else {
		devs = append([]string{host.Device}, devs...)
	}
	at := slices.Index(args, "--api-key-file")
	split := []string{"--rpc", strings.Join(spec.Workers, ","), "--device", strings.Join(devs, ","), "--tensor-split", strings.Join(ts, ",")}
	roles = [][]string{slices.Concat(args[:at], split, args[at:])}
	worker := []string{"--host", "{bind}", "--port", "{port}"}
	if settings["worker_model_dir"] == true {
		worker = append(worker, "--model-dir", "{models}")
	}
	for range spec.Workers {
		roles = append(roles, worker)
	}
	return roles, env, nil
}

// groupLaunchDiffs is launchDiffs for a group twin: every role's program,
// arguments and environment in the twin's plan against Go's launch of the
// same shape with the twin's split (shareNote). The workers' addresses are
// placeholders on both sides.
func groupLaunchDiffs(p, gp, tp, twinOpts, settings map[string]any, nodes map[string]NodeFact) []PlanDiff {
	roles := list(obj(tp["script"])["roles"])
	parts, _ := twinWeights(twinOpts)
	if len(parts) != len(roles) {
		return []PlanDiff{{"launch (the twin's split)", fmt.Sprintf("%d weight(s)", len(parts)), fmt.Sprintf("%d role(s)", len(roles))}}
	}
	var weights []int64
	for _, w := range parts {
		weights = append(weights, int64(w))
	}
	ctx, ok := num(gp["ctx"]) // what Go launches with
	if !ok {
		ctx, _ = num(p["ctx"])
	}
	argv, env, err := goGroupLaunch(p, ctx, settings, weights, nodes[str(gp["host_node"])], wholeOr(twinOpts["n_layer"], 0))
	if err != nil {
		return []PlanDiff{{"launch (Go's)", err.Error(), "not compared"}}
	}
	var out []PlanDiff
	for i, r := range roles {
		program, want := agentproto.ProgramRPCServer, map[string]string{}
		if i == 0 {
			program, want = agentproto.ProgramLlamaServer, env
		}
		out = append(out, roleDiffs(fmt.Sprintf("launch of part %d: ", i+1), program, argv[i], want, obj(r))...)
	}
	return out
}

// swapWarnings are a swap's warnings for n's twin, planned on node and
// taken on the model test mt: a node the model was not tested on, unless any
// node of the platform may host it, and workers the test did not have.
func swapWarnings(n string, twin map[string]any, mt *ModelTest, node string, platforms map[string]string) []string {
	opts, tested := obj(twin["options"]), mt.Nodes
	var out []string
	if isGroupSplit(str(twin["script"])) {
		tested = mt.Nodes[:min(1, len(mt.Nodes))] // the host; the workers' nodes are any
		if w := wholeOr(opts["workers"], 0); w > 0 && len(mt.Nodes) == 1 {
			out = append(out, fmt.Sprintf("%s runs on %d nodes, but its model was tested on one node only (%s): its first load is the first with workers", n, w+1, mt.Nodes[0]))
		} else if w > 0 {
			for _, id := range mt.Nodes[1:] {
				if pf := platforms[id]; pf != str(opts["group_platform"]) {
					out = append(out, fmt.Sprintf("%s has workers of platform %s, but its model was tested with a worker on node %s (platform %q)", n, str(opts["group_platform"]), id, pf))
				}
			}
		}
		if fmt.Sprint(opts["host_from_group"]) == "true" {
			return out
		}
	}
	if !slices.Contains(tested, node) {
		out = append(out, fmt.Sprintf("%s runs on node %s, but its model was tested on node %s (the same platform, %s): its first load is the first on %s",
			n, node, strings.Join(tested, ", "), mt.Platform, node))
	}
	return out
}
