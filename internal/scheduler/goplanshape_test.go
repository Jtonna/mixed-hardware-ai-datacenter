package scheduler

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// TestGoPlanShape holds what the llama twin tool (examples/engines/llama/
// tools/twin) reads of a kind: llama profile's plan, and what its fake API
// serves: the placement is the placer's answer, in the placer's order and
// without role or share, while the memory rows are the load's real nodes,
// the host first.
func TestGoPlanShape(t *testing.T) {
	for _, c := range []struct {
		name   string
		mod    func(*core.Profile)
		placed []core.NodeID
	}{
		{"one forced node", func(p *core.Profile) {
			p.NeedsMiB, p.ForceNodes, p.Host = 9000, []string{"a"}, core.HostNode
		}, []core.NodeID{"a"}},
		{"a forced split, its host chosen at load time", func(p *core.Profile) {
			p.ForceNodes, p.TensorSplit = []string{"a", "b"}, []int{1, 2}
		}, []core.NodeID{"a", "b"}},
		{"automatic", func(*core.Profile) {}, []core.NodeID{"a", "b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := autoHarness(t, c.mod)
			h.viewChanged()
			r := h.c.dryPlan("m")
			if r.Action != PlanStart || r.HostNode == "" || r.Memory == nil || len(r.Placement) != len(c.placed) || len(r.Memory.Nodes) != len(c.placed) {
				t.Fatalf("%+v memory %+v", r, r.Memory)
			}
			for i, n := range r.Placement {
				if n.ID != c.placed[i] {
					t.Errorf("placement[%d] is %s, want %s", i, n.ID, c.placed[i])
				}
				if n.Role != "" || n.Share != 0 {
					t.Errorf("placement[%d] has role %q, share %v: the twin tool can read them now (goParts, goShares)", i, n.Role, n.Share)
				}
			}
			if r.Memory.Nodes[0].ID != r.HostNode {
				t.Errorf("the first memory row is %s, the host %s", r.Memory.Nodes[0].ID, r.HostNode)
			}
		})
	}
}

// TestGoPlanNamesItsSplit holds how the twin tool learns an automatic
// placement's split before a load (autoWeights): the plan names a projection
// run by its time, GET /api/needs lists that run with its command line, and
// the load then launches with that --tensor-split, the host's weight first.
func TestGoPlanNamesItsSplit(t *testing.T) {
	t.Run("host last", func(t *testing.T) { goPlanNamesItsSplit(t, 1) })
	t.Run("host first (an older agent)", func(t *testing.T) { goPlanNamesItsSplit(t, 0) })
}

// goPlanNamesItsSplit: shift is how far a device's place in the command
// line is behind its node's memory row, 1 with the host's device last.
func goPlanNamesItsSplit(t *testing.T, shift int) {
	h := autoHarness(t)
	if shift == 1 {
		h.c.view = deviceLastView{fakeView: h.view}
	}
	h.c.proj.rows = map[string]*projRow{}
	h.c.needs = outputSizer{NeedProvider: h.c.needs, out: qwen4Output}
	oracle := h.c.proj.oracle
	h.c.proj.oracle = func(p *core.Profile, pl core.Placement, in projInput) *projRow { // kept, as a pass's answer is
		row := oracle(p, pl, in)
		if row != nil {
			row.Doc.Argv = in.stored
			row.Doc.MeasuredAt = t0.Add(time.Duration(len(h.c.proj.rows)+1) * time.Second)
			h.c.proj.rows[row.Key] = row
		}
		return row
	}
	h.viewChanged()
	r := h.c.dryPlan("m")
	if r.Memory == nil || r.Memory.Projection == nil || r.Memory.Projection.State != "used" {
		t.Fatalf("the plan names no projection: %+v", r.Memory)
	}
	rows := r.Memory.Nodes
	var runs []ProjectionRow
	for _, p := range h.c.needsProjection().Projections {
		if p.MeasuredAt.Equal(r.Memory.Projection.MeasuredAt) {
			runs = append(runs, p)
		}
	}
	if len(runs) != 1 || len(runs[0].Devices) != len(rows) {
		t.Fatalf("%d runs of %v: %+v", len(runs), r.Memory.Projection.MeasuredAt, runs)
	}
	run := runs[0]
	arg := func(flag string) []string { return strings.Split(run.Argv[slices.Index(run.Argv, flag)+1], ",") }
	split := arg("--tensor-split")
	want, total := make([]float64, len(rows)), 0.0
	for j, d := range run.Devices {
		k := (j + shift) % len(rows)
		if n := rows[k]; d.ModelMiB != n.ProjectedModelMiB || d.ContextMiB != n.ProjectedContextMiB || d.ComputeMiB != n.ProjectedComputeMiB || d.Name != arg("--device")[j] {
			t.Fatalf("device %d is %+v (--device %v), the plan's row %+v", j, d, arg("--device"), n)
		}
		w, err := strconv.ParseFloat(split[j], 64)
		if err != nil {
			t.Fatal(err)
		}
		want[k], total = w, total+w
	}
	for i := range want {
		want[i] /= total
	}
	h.request("m")
	h.workersUpAll()
	got := h.lastHost().TensorSplit // fractions, the host's first
	if !slices.Equal(got, want) || got[0] == got[1] {
		t.Fatalf("the load splits %v, the run the plan names %v (they must be equal, and uneven to show the order)", got, want)
	}
}

// TestHostReserveOfTheTwinTool: the twin tool's group.go holds a copy of
// hostReserveMiB, since no route gives it.
func TestHostReserveOfTheTwinTool(t *testing.T) {
	if hostReserveMiB != 4096 {
		t.Errorf("hostReserveMiB is %d: change the copy in examples/engines/llama/tools/twin/group.go too", hostReserveMiB)
	}
}
