package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/fitparams"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// leastE2E is what the committed cases give: the floor of the check.
const leastE2E = 96

// R6b end to end, step 1 (llama-r6b-design.md section 2): a llama load's
// projection pass runs in the core with a tool output, and the plan's
// memory rows (PlanMemoryNode.WillTakeMiB) are compared with what a
// script computes from the same output with the llama library: fit_parse
// of the output, then projected_shares with the core-state terms (the
// node's runtime, the host's buffers). Each node's will-take must equal its
// share_mib, with the terms the library cannot compute yet off (no fill
// reserve, no host extra or counted host memory, no stored peak).
func TestR6bScriptNeedsEqualPlanMemoryRows(t *testing.T) {
	type output struct {
		name  string
		print func(h *harness, ef effProject) string
	}
	outs := []output{
		{"text", func(h *harness, ef effProject) string { return h.loopPrint(ef) }},
		{"text other split", func(h *harness, ef effProject) string {
			return fitPrint(h.passDevices(ef), [][3]int{{5000, 400, 90}, {7684, 801, 150}}, [3]int{316, 0, 20})
		}},
		{"json", func(h *harness, ef effProject) string { return h.loopJSON(ef) }},
		{"json self apart", func(h *harness, ef effProject) string {
			return fitJSON(projBuild, h.passDevices(ef), []jsonFig{{2684, 150, 111, 2, 2950}, {10000, 1051, 203, 3, 11258}}, 300, 16, jsonFig{316, 0, 12, 1, 314})
		}},
		{"json kv quant flash", func(h *harness, ef effProject) string {
			s := fitJSON(projBuild, h.passDevices(ef), []jsonFig{{2684, 150, 111, 2, 2946}, {10000, 1051, 203, 2, 11255}}, 316, 0, jsonFig{316, 0, 12, 1, 329})
			return strings.Replace(s, `"n_ctx":4096,`, `"n_ctx":32768,"type_k":"q8_0","type_v":"q8_0","flash_attn":"enabled",`, 1)
		}},
		{"json scratch", func(h *harness, ef effProject) string {
			s := fitJSON(projBuild, h.passDevices(ef), []jsonFig{{2684, 150, 111, 2, 2946}, {10000, 1051, 203, 2, 11255}}, 316, 0, jsonFig{316, 0, 12, 1, 329})
			s = strings.Replace(s, `"n_ctx":4096,`, `"n_ctx":32768,"type_k":"q8_0","type_v":"f16","flash_attn":"on",`, 1)
			return strings.ReplaceAll(s, `"self":2946}`, `"self":2946,"scratch":40}`)
		}},
	}
	type setting struct {
		name string
		set  func(h *harness)
	}
	settings := []setting{
		{"overhead 600", func(h *harness) {}},
		{"overhead 0", func(h *harness) { h.cfg.Defaults.DeviceOverheadMiB = 0 }},
		{"overhead 250", func(h *harness) { h.cfg.Defaults.DeviceOverheadMiB = 250 }},
		{"residual on a", func(h *harness) {
			h.c.proj.residuals[residKey{"a", h.c.llamaBuild}] = &hostOH{HostOverhead: needstore.HostOverhead{MiB: 420}}
		}},
		{"residual on a, other build", func(h *harness) {
			h.c.proj.residuals[residKey{"a", "other0"}] = &hostOH{HostOverhead: needstore.HostOverhead{MiB: 380}}
		}},
		{"residual on b same kind", func(h *harness) {
			h.c.proj.residuals[residKey{"b", "other0"}] = &hostOH{HostOverhead: needstore.HostOverhead{MiB: 510}}
		}},
		{"split 20/29", func(h *harness) { h.cfg.Profiles["loop"].TensorSplit = []int{20, 29} }},
		{"split 43/6", func(h *harness) { h.cfg.Profiles["loop"].TensorSplit = []int{43, 6} }},
	}
	lib, err := llamalib.Load()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	var bad, skipped []string
	for _, o := range outs {
		for _, st := range settings {
			where := o.name + " | " + st.name
			h := loopTight(t)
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
			devices := h.passDevices(ef)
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
			// the script's side: the tool's output as probe() gives it
			var out any = stdout
			if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
				v, err := llamalib.DecodeJSON(stdout)
				if err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				out = v
			}
			r, err := lib.Call("fit_parse", out, devices, projFileBytes)
			if err != nil {
				t.Fatal(err)
			}
			pr := r.([]any)
			if e, _ := pr[1].(string); e != "" {
				t.Fatalf("%s: fit_parse: %s", where, e)
			}
			terms := make([]any, len(devices))
			for i := range devices {
				j := in.order[i]
				rt, src := h.c.runtimeOn(pl.Nodes[j].ID)
				host := 0
				if i == in.hostedAt {
					if nd, ok := h.c.node(pl.Nodes[j].ID); ok && nd.SharedMemory {
						host = h.c.projectedHostMiBOn(p, h.c.proj.rows[in.key].Doc, true)
					}
				}
				terms[i] = llamalib.M{"runtime_mib": rt, "runtime_src": src, "host_mib": host, "logged": nil}
			}
			sr, err := lib.Call("projected_shares", pr[0], terms, h.c.devCkptCellMiB(p), h.c.dequantCellBytes(p))
			if err != nil {
				t.Fatalf("%s: projected_shares: %v", where, err)
			}
			shares := sr.([]any)
			need := map[core.NodeID]int64{}
			for i := range devices {
				need[pl.Nodes[in.order[i]].ID] = shares[i].(llamalib.M)["share_mib"].(int64)
			}
			for _, row := range rep.Memory.Nodes {
				n++
				if row.FillReserveMiB != 0 || row.HostMemoryMiB != 0 || row.Basis != BasisProjected {
					bad = append(bad, fmt.Sprintf("%s: node %s has terms this step leaves out: fill %d host memory %d basis %s", where, row.ID, row.FillReserveMiB, row.HostMemoryMiB, row.Basis))
					continue
				}
				if got, ok := need[row.ID]; !ok || got != int64(row.WillTakeMiB) {
					bad = append(bad, fmt.Sprintf("%s: node %s: Go will take %d MiB, the script needs %d", where, row.ID, row.WillTakeMiB, got))
				}
			}
		}
	}
	t.Logf("%d node rows compared, %d differences; not compared: %v", n, len(bad), skipped)
	if len(bad) > 0 {
		t.Fatalf("the script's needs differ from the plan's memory rows:\n%s", strings.Join(bad, "\n"))
	}
	if n < leastE2E {
		t.Fatalf("%d node rows compared, want at least %d", n, leastE2E)
	}
}
