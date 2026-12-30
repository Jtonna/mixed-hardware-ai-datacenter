package main

import (
	"fmt"
	"slices"
	"testing"
)

// A real profile and its real twin, planned by a real scheduler: equal, in
// the plan and in the launch.
func TestRealPlanPairIsEqual(t *testing.T) {
	p := realPair()
	if pc := comparePlans("example", p.Profile, p.Go, p.Twin, p.TwinOptions, 0); !pc.Equal || pc.Compared < 14 {
		t.Fatalf("%d compared, differences %+v", pc.Compared, pc.Differences)
	}
	if d := launchDiffs(p.Profile, p.Go, p.Twin, p.Settings); len(d) != 0 {
		t.Fatalf("launch: %+v", d)
	}
}

// The built-in plan says neither role nor share: they come from host_node
// and the profile's tensor_split, and a twin that has them otherwise is
// still a difference.
func TestGoRoleAndShare(t *testing.T) {
	weights := map[string]any{"weight_1": 33, "weight_2": 33, "weight_3": 34}
	const weighed = "placement[0].share (the twin's weight)"
	for _, c := range []struct {
		name  string
		split bool
		edit  func(prof, gp, tp map[string]any)
		field string // "": equal
	}{
		{"one node", false, nil, ""},
		{"one node, the twin's entry is no host", false, func(_, _, tp map[string]any) { obj(list(tp["placement"])[0])["role"] = "helper" }, "placement[0].role"},
		{"one node, the twin's share is not 1", false, func(_, _, tp map[string]any) { obj(list(tp["placement"])[0])["share"] = 0.5 }, "placement[0].share"},
		{"one node, hosted on the scheduler's machine", false, func(_, gp, _ map[string]any) { gp["host"], gp["host_node"] = "server", "" }, "placement[0].role"},
		{"split", true, nil, ""},
		{"split, hosted on the second node", true, func(_, gp, _ map[string]any) { gp["host_node"] = "node-2" }, "placement[1].role"},
		{"split, another tensor_split", true, func(prof, _, _ map[string]any) { prof["tensor_split"] = []any{40, 30, 30} }, weighed},
		{"split, no tensor_split", true, func(prof, _, _ map[string]any) { delete(prof, "tensor_split") }, weighed},
		{"split, a tensor_split of two", true, func(prof, _, _ map[string]any) { prof["tensor_split"] = []any{33, 67} }, weighed},
		{"split, a tensor_split of zeros", true, func(prof, _, _ map[string]any) { prof["tensor_split"] = []any{0, 0, 0} }, weighed},
		{"a plan that says its role", false, func(_, gp, _ map[string]any) { obj(list(gp["placement"])[0])["role"] = "helper" }, "placement[0].role"},
		{"a plan that says its share", false, func(_, gp, _ map[string]any) { obj(list(gp["placement"])[0])["share"] = 0.25 }, "placement[0].share"},
	} {
		t.Run(c.name, func(t *testing.T) {
			prof, gp, tp, opts := llamaProfile(), goPlan(), twinPlan("b1"), map[string]any(nil)
			if c.split {
				prof, gp, tp, opts = splitProfile(), splitGoPlan(), splitTwinPlan(splitNeeds), weights
			}
			if c.edit != nil {
				c.edit(prof, gp, tp)
			}
			pc := comparePlans("p", prof, gp, tp, opts, 0)
			has := slices.ContainsFunc(pc.Differences, func(d PlanDiff) bool { return d.Field == c.field })
			if c.field == "" && !pc.Equal || c.field != "" && !has {
				t.Fatalf("equal %v, want a difference in %q: %+v", pc.Equal, c.field, pc.Differences)
			}
		})
	}
}

// Weights that add up to nothing are no share: they never match a profile
// without weights.
func TestNoWeightsMatchNoWeights(t *testing.T) {
	prof := splitProfile()
	delete(prof, "tensor_split")
	pc := comparePlans("p", prof, splitGoPlan(), splitTwinPlan(splitNeeds), map[string]any{"weight_1": 0, "weight_2": 0, "weight_3": 0}, 0)
	if pc.Equal || len(pc.Differences) != 3 {
		t.Fatalf("equal %v: %+v", pc.Equal, pc.Differences)
	}
}

// No plan of the fixtures has a field the real ones do not have: a tool
// that reads one would pass here and refuse every real profile.
func TestFakePlansHaveTheRealShape(t *testing.T) {
	real := realPair()
	for name, c := range map[string]struct{ fake, real map[string]any }{
		"one node, built-in": {goPlan(), real.Go},
		"one node, twin":     {twinPlan("b1"), real.Twin},
		"split, built-in":    {splitGoPlan(), real.Go},
		"split, twin":        {splitTwinPlan(splitNeeds), real.Twin},
	} {
		for _, f := range extraFields("", c.fake, c.real) {
			t.Errorf("%s: %s is in no real plan", name, f)
		}
	}
	for _, k := range []string{"role", "share"} {
		if _, ok := obj(list(real.Go["placement"])[0])[k]; ok {
			t.Errorf("the saved built-in plan has a %s, which the scheduler does not write", k)
		}
	}
}

// extraFields are the fields of a that b lacks; a list's entries are
// compared with b's first.
func extraFields(at string, a, b any) (out []string) {
	switch x := a.(type) {
	case map[string]any:
		y := obj(b)
		for k, v := range x {
			if w, ok := y[k]; !ok {
				out = append(out, at+"."+k)
			} else {
				out = append(out, extraFields(at+"."+k, v, w)...)
			}
		}
	case []any:
		if y := list(b); len(y) > 0 {
			for i, v := range x {
				out = append(out, extraFields(fmt.Sprintf("%s[%d]", at, i), v, y[0])...)
			}
		}
	}
	return out
}
