package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fitparams"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// leastNeedsE2E is what the committed cases give: the floor of the check.
const leastNeedsE2E = 104

// The planner end to end (R6c): a llama load's projection pass runs in the
// core with a tool output, and every plan memory row is compared with what
// the llama library's planner gives from the same output: projection_input
// for the run, fit_parse, then projected_needs (projected_shares, the
// host's line, reserved_needs), for the loop profile hosted on a node.
// Unlike R6b's step every term is on: the
// fill reserve, host_overhead_mib, the counted host memory, a
// shared-memory host, the margin. The terms are the core's (runtimeOn and
// the others); where a script reads them from is the next step.
func TestR6cPlannerNeedsEqualPlanMemoryRows(t *testing.T) {
	type output struct {
		name  string
		print func(h *harness, ef effProject) string
	}
	outs := []output{
		{"text", func(h *harness, ef effProject) string { return h.loopPrint(ef) }},
		{"json", func(h *harness, ef effProject) string { return h.loopJSON(ef) }},
		{"json self apart", func(h *harness, ef effProject) string {
			return fitJSON(projBuild, h.passDevices(ef), []jsonFig{{2684, 150, 111, 2, 2950}, {10000, 1051, 203, 3, 11258}}, 300, 16, jsonFig{316, 0, 12, 1, 314})
		}},
		{"json kv quant flash", func(h *harness, ef effProject) string {
			s := fitJSON(projBuild, h.passDevices(ef), []jsonFig{{2684, 150, 111, 2, 2946}, {10000, 1051, 203, 2, 11255}}, 316, 0, jsonFig{316, 0, 12, 1, 329})
			return strings.Replace(s, `"n_ctx":4096,`, `"n_ctx":32768,"type_k":"q8_0","type_v":"q8_0","flash_attn":"enabled",`, 1)
		}},
	}
	type setting struct {
		name string
		set  func(h *harness)
	}
	settings := []setting{
		{"all off", func(h *harness) {}},
		{"fill 16 KiB/token", func(h *harness) { h.cfg.Defaults.FillReserveKiBPerToken = 16 }},
		{"host overhead 300", func(h *harness) { h.cfg.Defaults.HostOverheadMiB = 300 }},
		{"margin 200", func(h *harness) { h.cfg.Defaults.MarginMeasuredMiB = 200 }},
		{"shared host", func(h *harness) { h.view.modify(h.loopHost(), func(n *core.Node) { n.SharedMemory = true }) }},
		{"shared host, overhead, fill", func(h *harness) {
			h.view.modify(h.loopHost(), func(n *core.Node) { n.SharedMemory = true })
			h.cfg.Defaults.HostOverheadMiB, h.cfg.Defaults.FillReserveKiBPerToken = 250, 8
		}},
		{"shared worker", func(h *harness) {
			for _, pn := range h.forcedPlacement("loop").Nodes {
				if pn.ID != h.loopHost() {
					h.view.modify(pn.ID, func(n *core.Node) { n.SharedMemory = true })
				}
			}
			h.cfg.Defaults.MarginMeasuredMiB = 120
		}},
		{"count host memory", func(h *harness) { h.cfg.Defaults.CountHostMemory = true; h.cfg.Defaults.FillReserveKiBPerToken = 4 }},
		{"residual on a", func(h *harness) {
			h.c.proj.residuals[residKey{"a", h.c.llamaBuild}] = &hostOH{HostOverhead: needstore.HostOverhead{MiB: 420}}
		}},
		{"split 20/29, fill", func(h *harness) {
			h.cfg.Profiles["loop"].TensorSplit = []int{20, 29}
			h.cfg.Defaults.FillReserveKiBPerToken = 32
		}},
		{"host last", func(h *harness) { h.c.view = deviceLastView{fakeView: h.view} }},
		{"host last, split 43/6, fill, shared host", func(h *harness) {
			h.c.view = deviceLastView{fakeView: h.view}
			h.cfg.Profiles["loop"].TensorSplit = []int{43, 6}
			h.cfg.Defaults.FillReserveKiBPerToken = 16
			h.view.modify(h.loopHost(), func(n *core.Node) { n.SharedMemory = true })
		}},
		{"split 43/6, overhead", func(h *harness) {
			h.cfg.Profiles["loop"].TensorSplit = []int{43, 6}
			h.cfg.Defaults.HostOverheadMiB = 700
		}},
	}
	lib, err := llamalib.Load()
	if err != nil {
		t.Fatal(err)
	}
	n, moved := 0, 0
	var bad, skipped []string
	for _, o := range outs {
		for _, st := range settings {
			where := o.name + " | " + st.name
			h := loopTight(t)
			h.cfg.Profiles["loop"].Host = core.HostNode
			h.cfg.Defaults.FillReserveKiBPerToken = 0
			h.cfg.Defaults.HostOverheadMiB = 0
			if h.c.proj.residuals == nil {
				h.c.proj.residuals = map[residKey]*hostOH{}
			}
			st.set(h)
			h.viewChanged()
			p := h.cfg.Profiles["loop"]
			h.request("loop")
			if len(h.projects) == 0 {
				skipped = append(skipped, where+": no pass")
				continue
			}
			ef := h.lastProject()
			stdout := o.print(h, ef)
			h.step(evProjected{job: ef.job, res: fitparams.Result{Stdout: stdout, Took: time.Second}})
			h.passStopSeen()
			rep := h.c.dryPlan("loop")
			if rep.Memory == nil || len(rep.Memory.Nodes) == 0 {
				skipped = append(skipped, fmt.Sprintf("%s: no memory rows (%s %s)", where, rep.Action, rep.Reason))
				continue
			}
			pl := h.forcedPlacement("loop")
			in, err := h.c.projectionInput(p, pl, projFileBytes)
			if err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			row := h.c.proj.rows[in.key]
			if row == nil {
				t.Fatalf("%s: no stored projection", where)
			}
			// the script's side: the tool's run, its output read, the needs
			hostID := hostOf(p, pl)
			host := slices.IndexFunc(pl.Nodes, func(n core.PlacedNode) bool { return n.ID == hostID })
			last := h.c.deviceOrderOf(p, pl) == DeviceOrderHostLast
			addrs := make([]string, len(pl.Nodes))
			for i, pn := range pl.Nodes {
				addrs[i] = pn.Addr
				if nd, ok := h.c.node(pn.ID); ok && addrs[i] == "" {
					addrs[i] = nd.Addr
				}
			}
			r, err := lib.Call("projection_input", profM(*p), clM(h.c.build, h.cfg.Defaults.HostNoMmap, h.cfg.Defaults.WorkerModelDir), placementM(pl), host, last, addrs, "{file:"+p.Model+"}")
			if err != nil {
				t.Fatalf("%s: projection_input: %v", where, err)
			}
			ri := r.([]any)
			if e, _ := ri[1].(string); e != "" {
				t.Fatalf("%s: projection_input: %s", where, e)
			}
			inp := ri[0].(llamalib.M)
			if got, want := fmt.Sprint(inp["order"]), fmt.Sprint(in.order); got != want {
				t.Fatalf("%s: order %s, Go %s", where, got, want)
			}
			if !slices.IsSorted(in.order) {
				moved++
			}
			var out any = stdout
			if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
				v, err := llamalib.DecodeJSON(stdout)
				if err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				out = v
			}
			r, err = lib.Call("fit_parse", out, inp["devices"], projFileBytes)
			if err != nil {
				t.Fatal(err)
			}
			pr := r.([]any)
			if e, _ := pr[1].(string); e != "" {
				t.Fatalf("%s: fit_parse: %s", where, e)
			}
			terms := make([]any, len(pl.Nodes))
			shared := make([]any, len(pl.Nodes))
			for j, pn := range pl.Nodes {
				rt, src := h.c.runtimeOn(pn.ID)
				terms[j] = llamalib.M{"runtime_mib": rt, "runtime_src": src, "logged": nil}
				nd, ok := h.c.node(pn.ID)
				shared[j] = ok && nd.SharedMemory
			}
			for i := range in.order {
				if l, ok := selfChecked(row, i); ok {
					terms[in.order[i]].(llamalib.M)["logged"] = llamalib.M{"model_mib": l.ModelMiB, "context_mib": l.ContextMiB, "compute_mib": l.ComputeMiB}
				}
			}
			extra := h.c.hostExtraBesideDevice(hostID) + h.c.hostTermOn(p, pl, hostID)
			var peaks any
			if pk, ok := h.c.peakFor(p, pl); ok {
				peaks = pk
			}
			r, err = lib.Call("projected_needs", pr[0], inp, terms, shared, h.c.devCkptCellMiB(p), h.c.dequantCellBytes(p),
				h.c.fillReserveMiB(p), extra, peaks, h.cfg.Defaults.MarginMeasuredMiB)
			if err != nil {
				t.Fatalf("%s: projected_needs: %v", where, err)
			}
			needs := r.([]any)
			for j, mr := range rep.Memory.Nodes {
				n++
				if mr.ID != pl.Nodes[j].ID {
					t.Fatalf("%s: row %d is %s, the placement's node %s", where, j, mr.ID, pl.Nodes[j].ID)
				}
				want := llamalib.M{"basis": mr.Basis, "weights_mib": int64(mr.WeightsMiB), "context_mib": int64(mr.ContextMiB),
					"host_mib": int64(mr.HostOverheadMiB + mr.HostMemoryMiB), "fill_mib": int64(mr.FillReserveMiB),
					"total_mib": int64(mr.WillTakeMiB), "margin_mib": int64(mr.MarginMiB), "margin_rule": mr.MarginRule}
				if d := llamalib.Diff(want, needs[j]); d != "" {
					bad = append(bad, fmt.Sprintf("%s: node %s: %s", where, mr.ID, d))
				}
			}
		}
	}
	t.Logf("%d node rows compared (%d runs with the host's device moved), %d differences; not compared: %v", n, moved, len(bad), skipped)
	if len(bad) > 0 {
		t.Fatalf("the planner's needs differ from the plan's memory rows:\n%s", strings.Join(bad, "\n"))
	}
	if n < leastNeedsE2E || moved == 0 {
		t.Fatalf("%d node rows compared, want at least %d; %d runs with the host's device moved, want some", n, leastNeedsE2E, moved)
	}
}

// loopHost is the node that hosts the loop profile.
func (h *harness) loopHost() core.NodeID {
	return hostOf(h.cfg.Profiles["loop"], h.forcedPlacement("loop"))
}
