package scheduler

import (
	"maps"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// A profile change while a request waits must not launch a plan made for
// the old definition: a run still under way is discarded and run again, a
// cached plan is dropped, and checkPlan refuses a plan whose build is not
// the profile's pin. This holds for an engines pin and, in the same way,
// for an edit of the script text or options without pins.

// withFakeB2 adds build b2 of engine fake to the test host for one test.
func withFakeB2(t *testing.T) {
	old := testScriptHost.engines
	eng := maps.Clone(old)
	eng["fake/b2"] = script.Engine{Name: "fake", Build: "b2", Runtime: agentproto.RuntimeProgram, Platforms: map[string][]string{"linux-x86_64": {"serve"}},
		Digests: map[string]string{"linux-x86_64": "d2"}}
	testScriptHost.engines = eng
	t.Cleanup(func() { testScriptHost.engines = old })
}

// editProfile applies a new configuration (a new snapshot, as a live apply
// makes) in which profile name is changed by edit.
func (h *harness) editProfile(name string, edit func(p *core.Profile)) {
	h.t.Helper()
	nc := *h.cfg
	nc.Profiles = maps.Clone(h.cfg.Profiles)
	np := *nc.Profiles[name]
	np.Engines = maps.Clone(np.Engines)
	np.Options = maps.Clone(np.Options)
	edit(&np)
	nc.Profiles[name] = &np
	h.cfg = &nc
	h.step(evConfig{cfg: &nc})
}

// launched is the build and device need of the last generic launch's plan.
func launched(t *testing.T, h *harness, profile string) (build string, deviceMiB int64) {
	t.Helper()
	in := h.c.insts[profile]
	if in == nil || in.script == nil || len(h.generics) == 0 {
		t.Fatalf("no launch of %s", profile)
	}
	return h.lastGeneric().Spec.Build, in.script.plan.Roles[0].Needs.DeviceMiB
}

// The reviewer's probe: pin b1, the script runs (held), the pin goes to b2,
// the run ends. Its result is discarded, the script runs again, b2 starts.
func TestScriptReplan_PinChangeDuringRun(t *testing.T) {
	withFakeB2(t)
	h, _ := scriptHarness(t)
	p := h.scripted("twin", scriptOn("a", "chat", 4000, 500, "on_demand"))
	p.Engines = map[string]string{"fake": "b1"}
	h.viewChanged()
	h.holdScripts = true
	h.request("twin")
	if len(h.heldScripts) != 1 {
		t.Fatalf("held %d", len(h.heldScripts))
	}
	h.editProfile("twin", func(p *core.Profile) { p.Engines["fake"] = "b2" })
	h.viewChanged()
	if len(h.heldScripts) != 2 {
		t.Fatalf("the script did not run again after the change: %d runs", len(h.heldScripts))
	}
	first, second := h.heldScripts[0], h.heldScripts[1]
	if first.req.Engines["fake"] != "b1" || second.req.Engines["fake"] != "b2" {
		t.Fatalf("runs pinned %v then %v", first.req.Engines, second.req.Engines)
	}
	h.holdScripts, h.heldScripts = false, nil
	h.step(h.runScript(first)) // the old run ends late: ignored
	if len(h.generics) != 0 {
		t.Fatalf("the old run's plan launched %s", h.lastGeneric().Spec.Build)
	}
	h.step(h.runScript(second))
	h.settleAll()
	if b, _ := launched(t, h, "twin"); b != "b2" {
		t.Fatalf("launched build %s, want the new pin b2", b)
	}
	if h.c.staleProfile(h.c.insts["twin"]) {
		t.Fatal("the new instance is stale")
	}
}

// A plan cached for a waiting request (within scriptReplan) is dropped by a
// pin change: the load that follows starts the new pin.
func TestScriptReplan_PinChangeDropsCachedPlan(t *testing.T) {
	withFakeB2(t)
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	short := f
	short.MemAvailableMiB = 1500
	sv.facts["d"] = short
	p := h.scripted("twin", scriptOn("d", "chat", 2000, 2000, "on_demand"))
	p.Engines = map[string]string{"fake": "b1"}
	h.viewChanged()
	w := h.request("twin")
	h.pending(w)
	if r := h.entry("twin").script; r == nil || r.plan == nil || r.plan.Roles[0].Build != "b1" {
		t.Fatalf("no cached b1 plan: %+v", r)
	}
	h.editProfile("twin", func(p *core.Profile) { p.Engines["fake"] = "b2" })
	sv.facts["d"] = f // room now, before scriptReplan is up
	h.viewChanged()
	h.settleAll()
	if b, _ := launched(t, h, "twin"); b != "b2" {
		t.Fatalf("launched build %s from the cached plan, want b2", b)
	}
}

// Without pins, the same path: an edit of the script (here its device
// need) while the run is under way, or of its options while its plan is
// cached, launches the new definition's plan. Before the fix both launched
// the old plan, with the instance holding the new profile, so it was not
// even marked stale.
func TestScriptReplan_ScriptEditWithoutPins(t *testing.T) {
	t.Run("run under way, script edit", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
		h.viewChanged()
		h.holdScripts = true
		h.request("s")
		h.editProfile("s", func(p *core.Profile) { p.Script = scriptOn("a", "chat", 3000, 500, "on_demand") })
		h.viewChanged()
		if len(h.heldScripts) != 2 {
			t.Fatalf("runs %d, want the script run again", len(h.heldScripts))
		}
		runs := h.heldScripts
		h.holdScripts, h.heldScripts = false, nil
		h.step(h.runScript(runs[0]))
		h.step(h.runScript(runs[1]))
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 3000 {
			t.Fatalf("launched the plan with device need %d, want the edited 3000", dev)
		}
	})
	t.Run("cached plan, options edit", func(t *testing.T) {
		h, sv := scriptHarness(t)
		f := sv.facts["d"]
		short := f
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		src := strings.Replace(scriptOn("d", "chat", 2000, 2000, "on_demand"), "device_mib = 2000", "device_mib = int(req.options[\"dev\"])", 1)
		p := h.scripted("s", src)
		p.Options = map[string]string{"dev": "2000"}
		h.viewChanged()
		w := h.request("s")
		h.pending(w)
		h.editProfile("s", func(p *core.Profile) { p.Options["dev"] = "1800" })
		sv.facts["d"] = f
		h.viewChanged()
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched the plan with device need %d, want the edited 1800", dev)
		}
	})
	t.Run("an edit for people keeps the run", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
		h.viewChanged()
		h.holdScripts = true
		h.request("s")
		h.editProfile("s", func(p *core.Profile) { p.Description = "now with words" })
		h.viewChanged()
		if len(h.heldScripts) != 1 {
			t.Fatalf("a description edit ran the script again: %d runs", len(h.heldScripts))
		}
	})
}

// The last check before a launch: a plan whose build is not the profile's
// pin is refused, naming both builds.
func TestScriptCheck_RefusesAPlanOffThePin(t *testing.T) {
	withFakeB2(t)
	h, _ := scriptHarness(t)
	p := h.scripted("twin", scriptOn("a", "chat", 4000, 500, "on_demand"))
	p.Engines = map[string]string{"fake": "b1"}
	h.viewChanged()
	pl := *mustPlan(t, h, "twin")
	np := *p
	np.Engines = map[string]string{"fake": "b2"}
	chk := h.c.checkPlan(&np, pl)
	want := "role serve names engine build fake/b1, but the profile pins fake to build b2"
	if chk.refuse == nil || !strings.Contains(chk.refuse.Message, want) {
		t.Fatalf("got %+v, want a refusal saying %q", chk.refuse, want)
	}
	if chk := h.c.checkPlan(p, pl); chk.refuse != nil {
		t.Fatalf("the plan on the pin is refused: %v", chk.refuse.Message)
	}
}

// R1b review nit: a cached plan for another build than the profile's pin
// (one applyConfig did not drop, here a profile changed in place) runs the
// script again; the request is not failed.
func TestScriptReplan_OffPinPlanRunsAgain(t *testing.T) {
	withFakeB2(t)
	h, sv := scriptHarness(t)
	f := sv.facts["d"]
	short := f
	short.MemAvailableMiB = 1500
	sv.facts["d"] = short
	p := h.scripted("twin", scriptOn("d", "chat", 2000, 2000, "on_demand"))
	p.Engines = map[string]string{"fake": "b1"}
	h.viewChanged()
	w := h.request("twin")
	h.pending(w)
	p.Engines["fake"] = "b2" // in place: the entry keeps its b1 plan
	sv.facts["d"] = f
	h.viewChanged()
	h.settleAll()
	h.pending(w) // not refused
	if b, _ := launched(t, h, "twin"); b != "b2" {
		t.Fatalf("launched %s, want b2 after the script ran again", b)
	}
}
