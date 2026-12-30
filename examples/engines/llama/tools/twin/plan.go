package main

import (
	"context"
	"fmt"
	"math"
	"slices"
)

// PlanDiff is one field where the Go plan and the twin's differ.
type PlanDiff struct {
	Field string `json:"field"`
	Go    any    `json:"go"`
	Twin  any    `json:"twin"`
}

// PlanCompare is one profile's plan comparison.
type PlanCompare struct {
	Profile     string     `json:"profile"`
	Go          string     `json:"go"`   // the kind: llama profile planned
	Twin        string     `json:"twin"` // the script profile planned
	Equal       bool       `json:"equal"`
	Compared    int        `json:"compared"`
	Differences []PlanDiff `json:"differences"`
	// Notes are what is allowed but worth knowing (a group twin's need above
	// Go's).
	Notes []string `json:"notes,omitempty"`
	// NotCompared says what a group twin's comparison leaves out (shareNote).
	NotCompared string `json:"not_compared,omitempty"`
	// Bodies are the planned profiles' bodies (Go's as profile, the
	// twin's as twin) on the revision the plans were made on.
	Bodies *BodyStamp `json:"bodies"`
}

// comparePlans compares the plan report of P (kind llama, body prof) with its twin's
// field by field: the action, the nodes in order with their role and
// share, the host, the need per node and the pinned build. Go's plan says
// neither role nor share (goRole, goShare). A script plan
// reports no model shares (the serving role 1, the others 0), so a split
// twin's shares are its weight options (twinOpts), which its launch uses.
// Two plans compare only when both would start now without victims, Go's
// has its memory rows, and the twin's roles run on Go's nodes and no
// others: two queued plans, or a twin with an extra role elsewhere, are
// not equal. hostRAM is the system RAM Go wants free on the host (hostRAM
// in group.go), 0 when it checks none.
func comparePlans(name string, prof, gp, tp, twinOpts map[string]any, hostRAM int64) PlanCompare {
	pc := PlanCompare{Profile: name, Go: name, Twin: name + TwinSuffix, Differences: []PlanDiff{}}
	check := func(field string, g, t any) {
		pc.Compared++
		if fmt.Sprint(g) != fmt.Sprint(t) {
			pc.Differences = append(pc.Differences, PlanDiff{field, g, t})
		}
	}
	checkStarts(check, gp, tp)
	gn, tn := list(gp["placement"]), list(tp["placement"])
	check("placement nodes", len(gn), len(tn))
	weights, total := twinWeights(twinOpts)
	for i := 0; i < len(gn) && i < len(tn); i++ {
		g, t := obj(gn[i]), obj(tn[i])
		f := fmt.Sprintf("placement[%d].", i)
		check(f+"id", str(g["id"]), str(t["id"]))
		check(f+"role", goRole(gp, g), str(t["role"]))
		gs := goShare(prof, i, len(gn))
		ts, _ := fnum(t["share"])
		if len(weights) > 0 {
			ts = 0
			if i < len(weights) && total > 0 {
				ts = float64(weights[i]) / float64(total)
			}
			f += "share (the twin's weight)"
		} else {
			f += "share"
		}
		check(f, round9(gs), round9(ts))
	}
	check("host_node", str(gp["host_node"]), str(tp["host_node"]))

	sc := obj(tp["script"])
	roles := list(sc["roles"])
	serving := ""
	for _, r := range roles {
		if obj(r)["serves"] == true {
			serving = str(obj(r)["node"])
		}
	}
	check("serving role's node", str(gp["host_node"]), serving)
	check("the twin's role nodes (must be Go's nodes)", nodeSet(gn, str(gp["host_node"])), roleNodes(roles))

	// the need per node: Go's will_take against what the twin's roles there
	// say they need (device; host RAM, which Go does not count for a twin
	// make accepts, must be 0)
	for _, n := range list(obj(gp["memory"])["nodes"]) {
		id := str(obj(n)["id"])
		g, _ := num(obj(n)["will_take_mib"])
		var dev, ram int64
		for _, r := range roles {
			if str(obj(r)["node"]) == id {
				d, _ := num(obj(r)["device_mib"])
				m, _ := num(obj(r)["ram_mib"])
				dev, ram = dev+d, ram+m
			}
		}
		check(needField(id), g, dev)
		var want int64
		if id == str(gp["host_node"]) {
			want = hostRAM
		}
		checkRAM(&pc, check, "need on "+id+" (host RAM MiB)", want, ram)
	}
	checkPin(&pc, check, tp)
	pc.Equal = len(pc.Differences) == 0
	return pc
}

// checkStarts: both plans start now without victims, and Go's has its
// memory rows.
func checkStarts(check func(string, any, any), gp, tp map[string]any) {
	for _, x := range []struct {
		side string
		plan map[string]any
	}{{"Go", gp}, {"twin", tp}} {
		check(x.side+" action (must start now)", "start", str(x.plan["action"]))
		check(x.side+" victims (must be none)", 0, len(list(x.plan["victims"])))
	}
	check("Go memory rows (must be present)", true, len(list(obj(gp["memory"])["nodes"])) > 0)
}

// checkPin: every role of the twin's plan runs the build it pins.
func checkPin(pc *PlanCompare, check func(string, any, any), tp map[string]any) {
	sc := obj(tp["script"])
	pin := str(obj(sc["engines"])["llama"])
	for i, r := range list(sc["roles"]) {
		check(fmt.Sprintf("roles[%d].build (the pin)", i), pin, str(obj(r)["build"]))
	}
	if pin == "" {
		pc.Differences = append(pc.Differences, PlanDiff{"script.engines.llama", "a pinned build", "none"})
	}
}

// goRole is the role of the entry g of Go's plan gp. The scheduler writes
// roles in script plans only (PlacedNodeStatus, scheduler/script.go); in
// Go's the host is host_node and every other node an RPC worker, "helper"
// as a script plan calls it.
func goRole(gp, g map[string]any) string {
	if id := str(g["id"]); id != "" && id == str(gp["host_node"]) {
		return "host"
	}
	return "helper"
}

// goShare is the share of entry i of the n in Go's plan of the profile
// prof, which its plan does not say either: all of the model on one node,
// else its tensor_split weight over their sum. -1, no share at all, when
// the profile has no weight for each node.
func goShare(prof map[string]any, i, n int) float64 {
	if n == 1 {
		return 1
	}
	ts := list(prof["tensor_split"])
	var total float64
	for _, w := range ts {
		v, _ := fnum(w)
		total += v
	}
	if len(ts) != n || total <= 0 {
		return -1
	}
	w, _ := fnum(ts[i])
	return w / total
}

// nodeSet is the sorted ids of a plan's placement and host node.
func nodeSet(placement []any, host string) []string {
	var out []string
	for _, n := range placement {
		out = append(out, str(obj(n)["id"]))
	}
	if host != "" {
		out = append(out, host)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// roleNodes is the sorted ids of the nodes a script plan's roles run on.
func roleNodes(roles []any) []string {
	var out []string
	for _, r := range roles {
		out = append(out, str(obj(r)["node"]))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// twinWeights are a split twin's weight_1..N options (nil for another
// twin) and their sum.
func twinWeights(opts map[string]any) ([]int64, int64) {
	var out []int64
	var total int64
	for i := 1; ; i++ {
		v, ok := opts[fmt.Sprintf("weight_%d", i)]
		if !ok {
			return out, total
		}
		w, _ := num(v)
		out, total = append(out, w), total+w
	}
}

func round9(f float64) float64 { return math.Round(f*1e9) / 1e9 }

// PlanOut is the plan subcommand's answer.
type PlanOut struct {
	Revision int64         `json:"revision"` // the configuration revision the plans were made on
	Profiles []PlanCompare `json:"profiles"`
	Equal    bool          `json:"equal"`
}

// Plans compares each profile's plan with its twin's, and the twin's CL
// table with the settings now (a setting changed since make). After a swap (P is
// kind script and P--llama holds the old body) it compares P--llama's Go
// plan with P's: the drift check, since Go's figures may move on (a higher
// learned need, a settings change) while the twin's stay as made.
func Plans(ctx context.Context, c *Client, names []string, tests []ModelTest) (*PlanOut, error) {
	return comparedPlans(ctx, c, names, false, tests)
}

// comparedPlans is Plans, and with launch it also compares the planned
// command line and environment of each one-node twin (launch.go) and each
// group twin (group.go) with Go's.
func comparedPlans(ctx context.Context, c *Client, names []string, launch bool, tests []ModelTest) (*PlanOut, error) {
	cfg, err := c.ConfigNow(ctx) // the export and the settings of one revision
	if err != nil {
		return nil, err
	}
	ex, settings := cfg.Export, cfg.Settings
	out := &PlanOut{Equal: true, Revision: ex.Revision}
	for _, n := range names {
		goName, twinName := n, n+TwinSuffix
		if _, swapped := ex.Profiles[n+LlamaSuffix]; swapped && kindOf(ex.Profiles[n]) == "script" {
			goName, twinName = n+LlamaSuffix, n
		}
		if err := twinLibrary(ctx, c, twinName, ex.Profiles[twinName]); err != nil {
			return nil, err
		}
		gp, err := c.Plan(ctx, goName)
		if err != nil {
			return nil, fmt.Errorf("plan of %s: %w", goName, err)
		}
		tp, err := c.Plan(ctx, twinName)
		if err != nil {
			return nil, fmt.Errorf("plan of %s: %w", twinName, err)
		}
		twinOpts, group := obj(ex.Profiles[twinName]["options"]), isGroupSplit(str(ex.Profiles[twinName]["script"]))
		nodes, runs, err := groupFacts(ctx, c, ex.Profiles[goName], gp)
		if err != nil {
			return nil, err
		}
		ram, _, ramErr := hostRAM(ex.Profiles[goName], gp, settings, nodes, runs)
		pc := PlanCompare{}
		if group {
			pc = compareGroupPlans(n, gp, tp, twinOpts, nodes, ram)
		} else {
			pc = comparePlans(n, ex.Profiles[goName], gp, tp, twinOpts, ram)
		}
		if ramErr != nil {
			pc.Differences = append(pc.Differences, PlanDiff{"the host RAM Go wants", ramErr.Error(), "not compared"})
		}
		pc.Go, pc.Twin = goName, twinName
		if l := learnedOf(tests, n+TwinSuffix, ex.Profiles[twinName]); l != nil && !group { // a group twin reads no load log
			l.accept(&pc)
		}
		pc.Compared++
		if settings["margin_refuses"] == true {
			pc.Differences = append(pc.Differences, PlanDiff{"margin_refuses", "on: Go keeps a margin above will_take_mib", "a script keeps none"})
		}
		// the twin's CL table against the settings now (cldrift.go)
		pc.Compared++
		pc.Differences = append(pc.Differences, clPlanDiffs(ex.Profiles[twinName], settings, cfg.EngineSettings)...)
		if launch {
			pc.Compared++
			if group {
				pc.Differences = append(pc.Differences, groupLaunchDiffs(ex.Profiles[goName], gp, tp, twinOpts, settings, nodes)...)
			} else {
				pc.Differences = append(pc.Differences, launchDiffs(ex.Profiles[goName], gp, tp, settings)...)
			}
		}
		pc.Equal = len(pc.Differences) == 0
		pc.Bodies = &BodyStamp{Revision: ex.Revision, Profile: n, ProfileSHA256: bodyHash(ex.Profiles[goName]), TwinSHA256: bodyHash(ex.Profiles[twinName])}
		out.Equal = out.Equal && pc.Equal
		out.Profiles = append(out.Profiles, pc)
	}
	return out, nil
}
