package scheduler

import "testing"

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
