package llama_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// linkSets are the link speeds (MB/s) given to a placement's nodes, by
// position, cycling: unknown speeds, console-like and fast links, a mix.
var linkSets = [][]float64{{0}, {11}, {11, 117.5, 0, 1250, 0.5, 40}}

// fileSizes are the model sizes in bytes the timeout is compared on:
// whole MiB, sizes that are not (a byte over, a stray tail), and sums of
// several shard files as model_bytes gives them.
var fileSizes = []int64{0, 1, 4096 << 20, 4096<<20 + 1, 19000 << 20, 61234<<20 + 12345, 3*(4000<<20) + 7, 7*(9999<<20) + 6*511}

// TestLoadTimeoutMatchesGo compares remote_shares and load_timeout_s with
// instance.RemoteShares and LoadTimeoutFor (the Go path's load timeout,
// lifecycle.go) on every profile and golden placement: the shares are the
// same, and load_timeout_s is Go's timeout rounded up to a whole second.
func TestLoadTimeoutMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	cases, _ := profileCases(t)
	var d diffs
	seen := map[string]bool{}
	nonBase := 0
	for _, c := range cases {
		p := c.p
		e := engine.For(p)
		prof := profDict(p)
		for _, pc := range placements() {
			pl := pc.Placement
			key := fmt.Sprint(p.TensorSplit, p.Kind, "|", pc.Name)
			if seen[key] { // the settings variants do not change the split
				continue
			}
			seen[key] = true
			for li, links := range linkSets {
				linkOf := map[core.NodeID]float64{}
				lk := kv{}
				for i, n := range pl.Nodes {
					linkOf[n.ID] = links[i%len(links)]
					lk = lk.with(string(n.ID), links[i%len(links)])
				}
				w := fmt.Sprintf("%s | %s | links %d", c.input+"/"+c.name, pc.Name, li)
				shares := instance.RemoteShares(engine.SplitFractions(e, p, pl), pl, func(id core.NodeID) float64 { return linkOf[id] })
				r := tuple(call(t, g, th, "remote_shares", prof, plDict(pl), lk))
				wantFr, wantLk := []any{}, []any{}
				for _, s := range shares {
					wantFr, wantLk = append(wantFr, s.Fraction), append(wantLk, s.LinkMBs)
				}
				d.check(w, "remote_shares fractions", wantFr, r[0])
				d.check(w, "remote_shares links", wantLk, r[1])
				for _, size := range fileSizes {
					dur := instance.LoadTimeoutFor(size, shares)
					want := int64((dur + time.Second - 1) / time.Second)
					if dur > instance.BaseLoadTimeout {
						nonBase++
					}
					d.check(fmt.Sprintf("%s | %d bytes", w, size), "load_timeout_s", want, call(t, g, th, "load_timeout_s", size, r[0], r[1]))
				}
			}
		}
	}
	t.Logf("%d timeouts above the 120 s base", nonBase)
	if nonBase < 1400 {
		t.Fatalf("only %d compared timeouts carry a transfer part: the test's input shrank", nonBase)
	}
	d.report(t, 3240) // what the committed fixtures give
}
