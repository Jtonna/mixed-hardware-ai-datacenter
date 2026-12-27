package scheduler

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// engineUses names the build of a script instance from its start to its
// end, and the plan of a request that waits in the queue.
func TestEngineUses_InstancesAndQueuedPlans(t *testing.T) {
	h, sv := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	if u := h.c.engineUses(); len(u) != 0 {
		t.Fatalf("uses before any load: %v", u)
	}
	w := h.request("s")
	u := h.c.engineUses()
	if len(u) != 1 || u[0] != (EngineUse{Engine: "fake", Build: "b1", Profile: "s", What: "instance starting"}) {
		t.Fatalf("starting: %+v", u)
	}
	h.healthy("s")
	gr := h.granted(w)
	if u := h.c.engineUses(); len(u) != 1 || u[0].What != "instance ready" {
		t.Fatalf("ready: %+v", u)
	}
	h.release(gr)
	h.unloadNow("s")
	h.noInst("s")
	if u := h.c.engineUses(); len(u) != 0 {
		t.Fatalf("after unload: %+v", u)
	}

	// a request that waits (system memory short on d) holds its plan
	f := sv.facts["d"]
	f.MemAvailableMiB = 1500
	sv.facts["d"] = f
	h.scripted("q", scriptOn("d", "chat", 2000, 2000, "on_demand"))
	h.viewChanged()
	w2 := h.request("q")
	h.pending(w2)
	u = h.c.engineUses()
	if len(u) != 1 || u[0] != (EngineUse{Engine: "fake", Build: "b1", Profile: "q", What: "queued plan"}) {
		t.Fatalf("queued: %+v", u)
	}
}

// A profile script that is running counts as a use of every build (it may
// have resolved any already); once it has planned, its plan's builds count.
func TestEngineUses_RunningScriptCountsAsUnknown(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.holdScripts = true
	w := h.request("s")
	h.pending(w)
	if len(h.heldScripts) != 1 {
		t.Fatalf("held runs: %d", len(h.heldScripts))
	}
	u := h.c.engineUses()
	if len(u) != 1 || !u[0].Unknown || u[0].Profile != "s" || u[0].Engine != "" {
		t.Fatalf("running: %+v", u)
	}
	h.holdScripts = false
	ef := h.heldScripts[0]
	h.heldScripts = nil
	h.step(h.runScript(ef))
	u = h.c.engineUses()
	if len(u) != 1 || u[0].Unknown || u[0] != (EngineUse{Engine: "fake", Build: "b1", Profile: "s", What: "instance starting"}) {
		t.Fatalf("after the run: %+v", u)
	}
}

// goneStore is an engine store in which the listed builds are gone.
type goneStore map[enginestore.Ref]bool

func (g goneStore) Get(r enginestore.Ref) (enginestore.Package, bool) {
	return enginestore.Package{Ref: r}, !g[r]
}

// A plan whose build was removed from the store after the script resolved
// it is refused at the scheduler, before anything is sent to an agent.
func TestScript_PlanNamingARemovedBuildIsRefused(t *testing.T) {
	h, _ := scriptHarness(t)
	h.c.engines = goneStore{{Engine: "fake", Build: "b1"}: true}
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	e := h.failed(h.request("s"), http.StatusServiceUnavailable, ReasonScriptRefused)
	if !strings.Contains(e.Error(), "fake/b1, which is no longer in the engine store") {
		t.Fatalf("%v", e)
	}
	if len(h.generics) != 0 {
		t.Fatalf("a launch was sent: %+v", h.generics)
	}
	// the build is back: the plan goes ahead
	h.c.engines = goneStore{}
	h.clk.Advance(scriptReplan + time.Second)
	w := h.request("s")
	h.healthy("s")
	h.granted(w)
}
