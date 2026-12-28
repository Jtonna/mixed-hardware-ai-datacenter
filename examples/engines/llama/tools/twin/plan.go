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
	// Bodies are the planned profiles' bodies (Go's as profile, the
	// twin's as twin) on the revision the plans were made on.
	Bodies *BodyStamp `json:"bodies"`
}

// comparePlans compares the plan report of P (kind llama) with its twin's
// field by field: the action, the nodes in order with their role and
// share, the host, the need per node and the pinned build. A script plan
// reports no model shares (the serving role 1, the others 0), so a split
// twin's shares are its weight options (twinOpts), which its launch uses.
// A host: server twin's plan has the scheduler's machine first, as its
// serving role's node, where the Go plan lists only the forced nodes; its
// RAM there is compared with Go's host_room.this_mib.
// Two plans compare only when both would start now without victims, Go's
// has its memory rows, and the twin's roles run on Go's nodes (and, for a
// server twin, the scheduler's machine) and no others: two queued plans,
// or a twin with an extra role elsewhere, are not equal.
func comparePlans(name string, gp, tp, twinOpts map[string]any) PlanCompare {
	pc := PlanCompare{Profile: name, Go: name, Twin: name + TwinSuffix, Differences: []PlanDiff{}}
	check := func(field string, g, t any) {
		pc.Compared++
		if fmt.Sprint(g) != fmt.Sprint(t) {
			pc.Differences = append(pc.Differences, PlanDiff{field, g, t})
		}
	}
	for _, x := range []struct {
		side string
		plan map[string]any
	}{{"Go", gp}, {"twin", tp}} {
		check(x.side+" action (must start now)", "start", str(x.plan["action"]))
		check(x.side+" victims (must be none)", 0, len(list(x.plan["victims"])))
	}
	check("Go memory rows (must be present)", true, len(list(obj(gp["memory"])["nodes"])) > 0)
	gn, tn := list(gp["placement"]), list(tp["placement"])
	_, server := twinOpts["host_ram_mib"]
	check("Go host", map[bool]string{false: "node", true: "server"}[server], str(gp["host"]))
	goHost, twinHost := str(gp["host_node"]), str(tp["host_node"])
	if server && len(tn) > 0 {
		// the twin's first placement entry is the scheduler's machine
		t := obj(tn[0])
		check("placement[0] (the scheduler's machine).role", "host", str(t["role"]))
		check("placement[0] (the scheduler's machine).id", twinHost, str(t["id"]))
		goHost, tn = twinHost, tn[1:]
		forced := false
		for _, g := range gn {
			forced = forced || str(obj(g)["id"]) == twinHost
		}
		check("the serving role on a forced node", false, forced)
	}
	check("placement nodes", len(gn), len(tn))
	weights, total := twinWeights(twinOpts)
	if server && len(weights) == 0 {
		weights, total = []int64{1}, 1 // one node holds the whole model
	}
	for i := 0; i < len(gn) && i < len(tn); i++ {
		g, t := obj(gn[i]), obj(tn[i])
		f := fmt.Sprintf("placement[%d].", i)
		check(f+"id", str(g["id"]), str(t["id"]))
		if !server { // a host: server Go plan gives its nodes no role
			check(f+"role", str(g["role"]), str(t["role"]))
		}
		gs, _ := fnum(g["share"])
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
	check("host_node", goHost, twinHost)

	sc := obj(tp["script"])
	roles := list(sc["roles"])
	serving := ""
	for _, r := range roles {
		if obj(r)["serves"] == true {
			serving = str(obj(r)["node"])
		}
	}
	check("serving role's node", goHost, serving)
	check("the twin's role nodes (must be Go's nodes)", nodeSet(gn, goHost), roleNodes(roles))
	if server {
		var goRAM, twinRAM int64
		if hr := obj(gp["host_room"]); hr != nil {
			goRAM, _ = num(hr["this_mib"])
		}
		for _, r := range roles {
			if obj(r)["serves"] == true {
				twinRAM, _ = num(obj(r)["ram_mib"])
			}
		}
		check("host RAM on the scheduler's machine (MiB)", goRAM, twinRAM)
	}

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
		check("need on "+id+" (device MiB)", g, dev)
		check("need on "+id+" (host RAM MiB)", 0, ram)
	}
	pin := str(obj(sc["engines"])["llama"])
	for i, r := range roles {
		check(fmt.Sprintf("roles[%d].build (the pin)", i), pin, str(obj(r)["build"]))
	}
	if pin == "" {
		pc.Differences = append(pc.Differences, PlanDiff{"script.engines.llama", "a pinned build", "none"})
	}
	pc.Equal = len(pc.Differences) == 0
	return pc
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

// Plans compares each profile's plan with its twin's. After a swap (P is
// kind script and P--llama holds the old body) it compares P--llama's Go
// plan with P's: the drift check, since Go's figures may move on (a higher
// learned need, a settings change) while the twin's stay as made.
func Plans(ctx context.Context, c *Client, names []string) (*PlanOut, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	out := &PlanOut{Equal: true, Revision: ex.Revision}
	for _, n := range names {
		goName, twinName := n, n+TwinSuffix
		if _, swapped := ex.Profiles[n+LlamaSuffix]; swapped && kindOf(ex.Profiles[n]) == "script" {
			goName, twinName = n+LlamaSuffix, n
		}
		gp, err := c.Plan(ctx, goName)
		if err != nil {
			return nil, fmt.Errorf("plan of %s: %w", goName, err)
		}
		tp, err := c.Plan(ctx, twinName)
		if err != nil {
			return nil, fmt.Errorf("plan of %s: %w", twinName, err)
		}
		pc := comparePlans(n, gp, tp, obj(ex.Profiles[twinName]["options"]))
		pc.Go, pc.Twin = goName, twinName
		pc.Bodies = &BodyStamp{Revision: ex.Revision, Profile: n, ProfileSHA256: bodyHash(ex.Profiles[goName]), TwinSHA256: bodyHash(ex.Profiles[twinName])}
		out.Equal = out.Equal && pc.Equal
		out.Profiles = append(out.Profiles, pc)
	}
	return out, nil
}
