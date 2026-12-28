package main

import (
	"context"
	"fmt"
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
	Twin        string     `json:"twin"`
	Equal       bool       `json:"equal"`
	Compared    int        `json:"compared"`
	Differences []PlanDiff `json:"differences"`
}

// comparePlans compares the plan report of P (kind llama) with its twin's
// field by field: the action, the nodes in order with their role and
// share, the host, the need per node and the pinned build.
func comparePlans(name string, gp, tp map[string]any) PlanCompare {
	pc := PlanCompare{Profile: name, Twin: name + TwinSuffix, Differences: []PlanDiff{}}
	check := func(field string, g, t any) {
		pc.Compared++
		if fmt.Sprint(g) != fmt.Sprint(t) {
			pc.Differences = append(pc.Differences, PlanDiff{field, g, t})
		}
	}
	check("action", str(gp["action"]), str(tp["action"]))
	check("victims", len(list(gp["victims"])), len(list(tp["victims"])))
	gn, tn := list(gp["placement"]), list(tp["placement"])
	check("placement nodes", len(gn), len(tn))
	for i := 0; i < len(gn) && i < len(tn); i++ {
		g, t := obj(gn[i]), obj(tn[i])
		f := fmt.Sprintf("placement[%d].", i)
		check(f+"id", str(g["id"]), str(t["id"]))
		check(f+"role", str(g["role"]), str(t["role"]))
		gs, _ := fnum(g["share"])
		ts, _ := fnum(t["share"])
		check(f+"share", gs, ts)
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

// PlanOut is the plan subcommand's answer.
type PlanOut struct {
	Profiles []PlanCompare `json:"profiles"`
	Equal    bool          `json:"equal"`
}

// Plans compares each profile's plan with its twin's.
func Plans(ctx context.Context, c *Client, names []string) (*PlanOut, error) {
	out := &PlanOut{Equal: true}
	for _, n := range names {
		gp, err := c.Plan(ctx, n)
		if err != nil {
			return nil, fmt.Errorf("plan of %s: %w", n, err)
		}
		tp, err := c.Plan(ctx, n+TwinSuffix)
		if err != nil {
			return nil, fmt.Errorf("plan of %s%s: %w", n, TwinSuffix, err)
		}
		pc := comparePlans(n, gp, tp)
		out.Equal = out.Equal && pc.Equal
		out.Profiles = append(out.Profiles, pc)
	}
	return out, nil
}
