package placer

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The margin on shared-memory nodes: a load that overfills such a node takes
// the whole machine down, so each one of a placement must hold its share of
// the need (by budget) and the margin.

func ps(id string, budget int) Candidate {
	c := nd(id, 1, budget)
	c.Shared = true
	return c
}

func marginReq(needMiB, marginMiB int) Request {
	return with(base(needMiB), func(r *Request) { r.MarginMiB = marginMiB })
}

func TestMargin_AddsANodeInsteadOfRefusing(t *testing.T) {
	free := []Candidate{ps("a", 12400), ps("b", 12400), ps("c", 12400), ps("d", 12400)}
	// 33000 over three is 11000 a node: with 1400 it fits, with 1401 it does
	// not, and a fourth node is taken.
	for margin, want := range map[int]int{0: 3, 1400: 3, 1401: 4} {
		p, err := Place(marginReq(33000, margin), free)
		if err != nil || len(p.Nodes) != want {
			t.Fatalf("margin %d: %v %v, want %d nodes", margin, placedIDs(p), err, want)
		}
	}
	_, err := Place(with(marginReq(33000, 1401), func(r *Request) { r.MaxPool = 3 }), free)
	if np := reasonOf(t, err); np.Reason != NoFit {
		t.Fatalf("at most 3 nodes: %v", np.Reason)
	}
}

func TestMargin_NotOnNodesWithTheirOwnMemory(t *testing.T) {
	if _, err := Place(marginReq(37200, 1000), []Candidate{nd("a", 1, 12400), nd("b", 1, 12400), nd("c", 1, 12400)}); err != nil {
		t.Fatal(err)
	}
	// a mixed set: the shared node takes 6000/26000 of the need
	mixed := []Candidate{ps("s", 6000), nd("d", 2, 20000)}
	if !FitsNodes(marginReq(21666, 1000), mixed) { // 5000 + 1000
		t.Fatal("21666: want a fit")
	}
	if FitsNodes(marginReq(21671, 1000), mixed) { // 5001 + 1000
		t.Fatal("21671: the shared node would be overfilled")
	}
}

// Whatever the placer returns, every shared-memory node holds its share, the
// margin and the reserve on its budget.
func TestMargin_NoPlacementOverfillsASharedNode(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	placed := 0
	for i := 0; i < 3000; i++ {
		var free []Candidate
		shared := map[core.NodeID]bool{}
		for j := 0; j < 1+r.Intn(6); j++ {
			c := nd(fmt.Sprintf("n%d", j), 1+r.Intn(3), 1024+r.Intn(14000))
			c.Shared = r.Intn(4) != 0
			shared[c.ID] = c.Shared
			free = append(free, c)
		}
		req := with(marginReq(1000+r.Intn(60000), 1+r.Intn(900)), func(q *Request) { q.PerNodeReserveMiB = r.Intn(500); q.MaxPool = 1 + r.Intn(5) })
		p, err := Place(req, free)
		if err != nil {
			continue
		}
		placed++
		sum := 0
		for _, pn := range p.Nodes {
			sum += pn.BudgetMiB
		}
		for _, pn := range p.Nodes {
			if share := float64(req.NeedMiB) * float64(pn.BudgetMiB) / float64(sum); shared[pn.ID] && share+float64(req.MarginMiB+req.PerNodeReserveMiB) > float64(pn.BudgetMiB) {
				t.Fatalf("case %d: node %s share %.0f on budget %d (%+v)", i, pn.ID, share, pn.BudgetMiB, req)
			}
		}
	}
	if placed < 500 {
		t.Fatalf("only %d cases placed", placed)
	}
}
