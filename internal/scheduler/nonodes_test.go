package scheduler

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// planNoPanic is profile p's plan; a panic is a test failure that names it.
func planNoPanic(t *testing.T, h *harness, what, p string) PlanReport {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: planning %s panicked: %v", what, p, r)
		}
	}()
	return h.plan(p)
}

// The 0.1.7 readiness crash: exclude_nodes written, then the tight
// settings, then every profile planned (GET /api/profiles) with no node
// left to place on. CheckCapacity divided by the number of candidate nodes
// in its configured-margin branch. Now every kind of profile is planned and
// requested without a panic, and none starts:
//   - a script asking fleet.place, on every tier or on one whose nodes are
//     all excluded: refused;
//   - a script naming an excluded node, and a command profile on the
//     excluded local node: refused by the exclusion;
//   - a script naming a node nobody has: never started.
func TestNoNodeLeft_EveryScriptAndCommandIsPlannedWithoutAPanic(t *testing.T) {
	views := map[string]func() []core.Node{
		"only the local node": func() []core.Node { return []core.Node{hostNode(6000)} },
		"local and others": func() []core.Node {
			return []core.Node{hostNode(6000), smallNode("a", 2, 15000), smallNode("b", 4, 15000)}
		},
	}
	for name, view := range views {
		h := fleetHarness(t).nodes(view()...)
		h.placed("auto", 7000)
		h.placed("tier", 7000, inTiers(1))
		h.placed("named", 7000, onNodes("a"))
		h.placed("unknown", 7000, onNodes("ghost"))
		h.command("cmd", 2000)
		h.viewChanged()
		all := []string{"auto", "tier", "named", "unknown", "cmd"}

		nc := cloneCfg(h.c.cfg)
		nc.ExcludeNodes = []string{"host-1", "a", "b"}
		h.step(evConfig{cfg: nc})
		plans := func(stage string) map[string]PlanReport {
			out := map[string]PlanReport{}
			for _, p := range all {
				out[p] = planNoPanic(t, h, name+", "+stage, p)
			}
			return out
		}
		plans("excluded")
		tight := cloneCfg(h.c.cfg)
		reserveOn(tight, 300)
		h.step(evConfig{cfg: tight})
		ps := plans("excluded, then tight")
		for _, p := range all {
			if ps[p].Action != PlanReject {
				t.Errorf("%s: %s plan %s %q, want a refusal", name, p, ps[p].Action, ps[p].Reason)
			}
		}
		if ps["cmd"].ExcludedBy == "" || !strings.Contains(ps["cmd"].Reason, "excluded by config") {
			t.Errorf("%s: cmd refused for %q, not by the exclusion", name, ps["cmd"].Reason)
		}
		if _, ok := h.view.get("a"); ok && !strings.Contains(ps["named"].Reason, "excluded by config") {
			t.Errorf("%s: named refused for %q, not by the exclusion", name, ps["named"].Reason)
		}
		for _, p := range all {
			w := h.request(p)
			if h.c.insts[p] != nil {
				t.Errorf("%s: %s started with every node excluded", name, p)
			}
			if a, ok := h.peek(w); !ok || a.err == nil {
				t.Errorf("%s: %s not refused at once: %+v %v", name, p, a, ok)
			}
		}
	}
}

// The live cases once both small machines are excluded: the local node (by
// hostname) and another one (by id). Scripts name the excluded one alone,
// by either name, or with others; one script names a node that is paused;
// the command profiles run on the excluded local node; one script admits
// only the excluded machine's tier. With the defaults and the tight
// settings each is listed, planned and requested without a panic or an
// error of its own, is refused at once, and nothing starts.
func TestNoNodeLeft_TheExcludedMachineCases(t *testing.T) {
	const id = "02:00:00:00:00:44"
	small := laptop(id, 7000)
	small.Hostname = "node-s"
	nodes := func() []core.Node {
		b := smallNode("b", 4, 15000)
		b.Paused = true
		return []core.Node{hostNode(6000), small, smallNode("a", 2, 15000), b, smallNode("c", 6, 15000)}
	}
	named := map[string][]string{
		"small-by-name": {"node-s"}, "small-by-id": {id}, "small-and-one": {"node-s", "a"}, "one-and-small": {"a", "node-s"},
	}
	for _, tight := range []bool{false, true} {
		name := fmt.Sprintf("tight %v", tight)
		h := fleetHarness(t).nodes(nodes()...)
		for p, on := range named {
			h.placed(p, 5000, onNodes(on...))
		}
		h.placed("on-paused", 5000, onNodes("b"))
		h.placed("small-tier", 5000, inTiers(small.Priority))
		h.command("cmd-1", 5400)
		h.command("cmd-2", 6000)
		h.viewChanged()
		nc := cloneCfg(h.c.cfg)
		nc.ExcludeNodes = []string{"host-1", id}
		if tight {
			reserveOn(nc, 300)
		}
		h.step(evConfig{cfg: nc})

		var all []string
		for p := range h.c.cfg.Profiles {
			all = append(all, p)
		}
		sort.Strings(all)
		for _, p := range all {
			r := planNoPanic(t, h, name, p)
			if r.Action != PlanReject {
				t.Errorf("%s: %s plan %s %q, want a refusal", name, p, r.Action, r.Reason)
			}
			command := strings.HasPrefix(p, "cmd-")
			if (named[p] != nil || command) && !strings.Contains(r.Reason, "excluded by config") || command && r.ExcludedBy == "" {
				t.Errorf("%s: %s refused for %q, not by the exclusion", name, p, r.Reason)
			}
			if p == "on-paused" && !strings.Contains(r.Reason, "paused by an operator") {
				t.Errorf("%s: on-paused refused for %q", name, r.Reason)
			}
			w := h.request(p)
			a, ok := h.peek(w)
			if !ok || a.err == nil {
				t.Errorf("%s: %s not refused at once", name, p)
			} else if a.err.Status == http.StatusInternalServerError {
				t.Errorf("%s: %s answered with an internal error: %v", name, p, a.err)
			}
			if h.c.insts[p] != nil || h.c.entries[p] != nil {
				t.Errorf("%s: %s started or queued", name, p)
			}
		}
		if _, err := func() (st Status, err error) {
			defer func() {
				if v := recover(); v != nil {
					err = fmt.Errorf("status panicked: %v", v)
				}
			}()
			return h.c.statusDoc(), nil
		}(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
