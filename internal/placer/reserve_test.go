package placer

import (
	"testing"
)

// The memory reservation rule in the placer: the fill reserve is taken off
// every node, and the margin is held on each shared-memory node.

func TestReserve_FitTable(t *testing.T) {
	three := func(b int) []Candidate { return []Candidate{ps("a", b), ps("b", b), ps("c", b)} }
	tests := []struct {
		name  string
		req   Request
		nodes []Candidate
		fits  bool
	}{
		// 27000 measured over three of 10000: 9000 a node.
		{"no margin", base(27000), three(10000), true},
		{"fixed 300: 9300 <= 10000", with(base(27000), func(r *Request) { r.MarginMiB = 300 }), three(10000), true},
		{"fixed 1001: 10001 > 10000", with(base(27000), func(r *Request) { r.MarginMiB = 1001 }), three(10000), false},
		{"fixed 300 + reserve 700: 10000", with(base(27000), func(r *Request) { r.MarginMiB, r.PerNodeReserveMiB = 300, 700 }), three(10000), true},
		{"fixed 300 + reserve 701", with(base(27000), func(r *Request) { r.MarginMiB, r.PerNodeReserveMiB = 300, 701 }), three(10000), false},
		{"reserve on dedicated nodes: sum 30000 - 3x1000 >= 27000", with(base(27000), func(r *Request) { r.PerNodeReserveMiB = 1000 }),
			[]Candidate{nd("a", 1, 10000), nd("b", 1, 10000), nd("c", 1, 10000)}, true},
		{"reserve on dedicated nodes: 3x1001 too much", with(base(27000), func(r *Request) { r.PerNodeReserveMiB = 1001 }),
			[]Candidate{nd("a", 1, 10000), nd("b", 1, 10000), nd("c", 1, 10000)}, false},
		// A configured margin holds a single shared-memory node too.
		{"single node, fixed 300: 9800 + 300 > 10000", with(base(9800), func(r *Request) { r.MarginMiB, r.MaxPool = 300, 1 }), three(10000)[:1], false},
		{"single node, no margin", with(base(9800), func(r *Request) { r.MaxPool = 1 }), three(10000)[:1], true},
		{"single node, reserve 201: 9800 + 201", with(base(9800), func(r *Request) { r.PerNodeReserveMiB, r.MaxPool = 201, 1 }), three(10000)[:1], false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Place(tc.req, tc.nodes)
			if (err == nil) != tc.fits {
				t.Fatalf("fits %v, want %v (err %v)", err == nil, tc.fits, err)
			}
			if got := FitsNodes(tc.req, tc.nodes); got != tc.fits && len(tc.nodes) <= tc.req.MaxPool {
				t.Fatalf("FitsNodes %v, want %v", got, tc.fits)
			}
		})
	}
}

// N4: the capacity refusal's required figure includes the fill reserve and
// the fixed margin of every node it counts, as the fit rule applies them.
func TestReserve_RequiredIncludesTheReserve(t *testing.T) {
	req := with(base(40000), func(r *Request) { r.MarginMiB, r.PerNodeReserveMiB = 300, 512 })
	req.MaxPool = 3
	err := CheckCapacity(req, []Candidate{ps("a", 10000), ps("b", 10000), ps("c", 10000)})
	np, ok := err.(*NoPlacement)
	if !ok || np.Reason != ExceedsCapacity {
		t.Fatalf("err %v", err)
	}
	if want := 40000 + 3*(512+300); np.RequiredMiB != want {
		t.Fatalf("required %d, want %d", np.RequiredMiB, want)
	}
}
