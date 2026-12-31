package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

func init() { testScriptHost.files["m/small.bin"] = 10 } // MiB; m/w.bin has 3000

// eventsOf is the history events of profile so far, oldest first.
func (h *harness) eventsOf(profile string) (out []history.Event) {
	for _, e := range h.histLog {
		if e.Profile == profile {
			out = append(out, e)
		}
	}
	return out
}

// naming puts a files.path line per file at the start of src's plan.
func naming(src string, files ...string) string {
	lines := ""
	for _, f := range files {
		lines += "    files.path(\"" + f + "\")\n"
	}
	return strings.Replace(src, "    e = ", lines+"    e = ", 1)
}

// The snapshot, the lease and every event of a script profile name its
// plan's largest file; nothing when the plan names none.
func TestPlanFile_InstanceLeaseAndEvents(t *testing.T) {
	for _, c := range []struct {
		files []string
		want  string
	}{{[]string{"m/w.bin"}, "m/w.bin"}, {[]string{"m/small.bin", "m/w.bin"}, "m/w.bin"}, {nil, ""}} {
		h, _ := scriptHarness(t)
		h.scripted("s", naming(scriptOn("a", "chat", 4000, 500, "on_demand"), c.files...))
		w := h.request("s")
		if got := h.c.instStatus(h.inst("s")).ModelFile; got != c.want {
			t.Errorf("%v: starting: %q", c.files, got)
		}
		h.healthy("s")
		gr := h.granted(w)
		if gr.ModelFile != c.want || h.c.instStatus(h.inst("s")).ModelFile != c.want {
			t.Errorf("%v: lease %q", c.files, gr.ModelFile)
		}
		h.release(gr)
		h.unloadNow("s")
		h.noInst("s")
		seen := map[string]bool{}
		for _, e := range h.eventsOf("s") {
			seen[e.Type] = true
			if e.ModelFile != c.want {
				t.Errorf("%v: event %s: %q", c.files, e.Type, e.ModelFile)
			}
		}
		if !seen[history.TLoadStarted] || !seen[history.TLoadFinished] || !seen[history.TInstanceUnloaded] {
			t.Errorf("%v: events %v", c.files, seen)
		}
	}
}

// A request refused on its plan is recorded with the plan's file; one whose
// script gave no plan, with none.
func TestPlanFile_Refusal(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("big", naming(scriptOn("a", "chat", 400000, 500, "on_demand"), "m/w.bin"))
	h.failed(h.request("big"), 503, ReasonDoesNotFit)
	h.scripted("bad", "def plan(req, fleet):\n    files.path(\"m/w.bin\")\n    fail(\"no\")\n")
	h.failed(h.request("bad"), 503, ReasonScriptRefused)
	for profile, want := range map[string]string{"big": "m/w.bin", "bad": ""} {
		evs := h.eventsOf(profile)
		if len(evs) != 1 || evs[0].Type != history.TRequestRefused || evs[0].ModelFile != want {
			t.Errorf("%s: %+v", profile, evs)
		}
	}
}

// What on_end made of an instance's log is recorded with that instance's
// file, though the instance is gone.
func TestPlanFile_EventAfterTheInstance(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.step(evScriptReduced{profile: "s", file: "m/w.bin", id: measuredID, err: errBoom})
	h.step(evScriptReduced{profile: "s", file: "m/w.bin", id: measuredID, end: true, err: errBoom})
	evs := h.eventsOf("s")
	if len(evs) != 2 || evs[0].ModelFile != "m/w.bin" || evs[1].ModelFile != "m/w.bin" {
		t.Fatalf("%+v", evs)
	}
}

// A command profile has no model file, in its snapshot and its events.
func TestPlanFile_CommandProfileHasNone(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7000))
	h.command("cmd", 100)
	gr := h.ready("cmd")
	if gr.ModelFile != "" || h.c.instStatus(h.inst("cmd")).ModelFile != "" {
		t.Errorf("lease %q", gr.ModelFile)
	}
	evs := h.eventsOf("cmd")
	if len(evs) == 0 {
		t.Fatal("no events")
	}
	for _, e := range evs {
		if e.ModelFile != "" {
			t.Errorf("event %s: %q", e.Type, e.ModelFile)
		}
	}
}
