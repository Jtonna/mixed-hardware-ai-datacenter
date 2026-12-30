package scheduler

import (
	"testing"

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
