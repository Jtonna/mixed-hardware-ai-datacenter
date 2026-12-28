package llama_test

import (
	"slices"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// fleet.place returns no tensor split: the library formats it. For every
// profile, variant and placement without the scheduler's machine (a node
// fleet.place never returns), a fleet.place answer carrying the
// placement's nodes, budgets and steady shares goes through placement_of
// and tensor_split_arg; the value must be the --tensor-split of the Go
// launch on that placement (or both refuse).
func TestTensorSplitFromAPlaceAnswerMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	cases, _ := profileCases(t)
	var d diffs
	for _, c := range cases {
		p, cfg := c.p, c.cfg
		e := engine.For(p)
		o := instance.OptionsFromConfig(cfg)
		prof, cl := profDict(p), clDict(cfg)
		for _, pc := range placements() {
			pl := pc.Placement
			if slices.ContainsFunc(pl.Nodes, func(n core.PlacedNode) bool { return n.Local }) {
				continue
			}
			argv, err := e.LaunchArgs(p, pl, 41000, o)
			want := ""
			if i := slices.Index(argv, "--tensor-split"); i >= 0 {
				want = argv[i+1]
			}
			pd, perr := starlark.Call(th, g["placement_of"], starlark.Tuple{answerOf(pl), toStar(nonNilI(pl.TensorSplit)),
				starlark.String(pl.Host), starlark.MakeInt(pl.HostReserveMiB), starlark.Bool(pl.HostDeviceFirst)}, nil)
			if perr != nil {
				t.Fatal(perr)
			}
			r := tuple(call(t, g, th, "tensor_split_arg", prof, pd, cl))
			w := c.String() + " | " + pc.Name
			if err != nil {
				// a launch Go refuses: the library refuses too, or the
				// refusal is not about the split (an address, a device)
				if r[1] == "" && want == "" {
					continue
				}
				d.check(w, "tensor split refused", llamacases.ErrText(err) != "", r[1] != "")
				continue
			}
			d.check(w, "--tensor-split", want, r[0])
		}
	}
	d.report(t, 100)
}

// answerOf is the fleet.place answer of a placement, as the builtin builds
// it (internal/script place.go placementValue).
func answerOf(pl core.Placement) starlark.Value {
	nodes := make([]starlark.Value, len(pl.Nodes))
	for i, n := range pl.Nodes {
		nodes[i] = starlarkstruct.FromStringDict(starlark.String("placed_node"), starlark.StringDict{
			"node": starlark.None, "id": starlark.String(n.ID),
			"budget_mib": starlark.MakeInt(n.BudgetMiB), "split_mib": starlark.MakeInt(n.SplitMiB),
		})
	}
	return starlarkstruct.FromStringDict(starlark.String("placement"), starlark.StringDict{
		"ok": starlark.True, "nodes": starlark.NewList(nodes), "victims": starlark.NewList(nil),
	})
}
