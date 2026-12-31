package llama_test

import (
	"slices"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// fleet.place returns no tensor split: the library formats it. For every
// profile, variant and placement without the scheduler's machine (a node
// fleet.place never returns), a fleet.place answer carrying the
// placement's nodes, budgets and steady shares goes through placement_of
// and tensor_split_arg; the value must be the --tensor-split of the Go
// launch on that placement (or both refuse).
func TestTensorSplitFromAPlaceAnswerMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	cases := profileCases(t)
	gos := openGo(t, "tensor-split")
	var d diffs
	for _, c := range cases {
		prof, cl := profDict(c.p), clDict(c.cl)
		for _, pc := range placements() {
			pl := pc.Placement
			if slices.ContainsFunc(pl.Nodes, func(n placedNode) bool { return n.Local }) {
				continue
			}
			w := c.String() + " | " + pc.Name
			a := gos.says(t, w, liveTensorSplit(liveOf(t, c), pl)...)
			goRefused, want := a[0].(bool), a[1].(string)
			pd, perr := starlark.Call(th, g["placement_of"], starlark.Tuple{answerOf(pl), toStar(nonNilI(pl.TensorSplit)),
				starlark.String(pl.Host), starlark.MakeInt(pl.HostReserveMiB), starlark.Bool(pl.HostDeviceFirst)}, nil)
			if perr != nil {
				t.Fatal(perr)
			}
			r := tuple(call(t, g, th, "tensor_split_arg", prof, pd, cl))
			if goRefused {
				// a launch Go refuses: the library refuses too, or the
				// refusal is not about the split (an address, a device)
				if r[1] == "" && want == "" {
					continue
				}
				d.check(w, "tensor split refused", true, r[1] != "")
				continue
			}
			d.check(w, "--tensor-split", want, r[0])
		}
	}
	d.report(t, 100)
}

// answerOf is the fleet.place answer of a placement, as the builtin builds
// it (internal/script place.go placementValue).
func answerOf(pl placement) starlark.Value {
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
