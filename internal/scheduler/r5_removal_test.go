package scheduler

import (
	"testing"
)

// After #49 (removing an engine's last build): a build a twin pins is a
// use, so it cannot be removed while the twin's figures are made for it
// (twin make and make --refresh write figures_build with the pin); once
// the refresh moves the pin to the new build, the old one has no use
// left from that twin (docs/releases.md, "llama build change", step 5).
func TestR5_ATwinsPinnedBuildIsAUse(t *testing.T) {
	withEngineLib(t)
	h, _ := scriptHarness(t)
	h.nodes(smallNode("a", 2, 15000))
	p := h.scripted("alpha", checkpointScript("on_end = load_log_on_end"))
	p.Engines = map[string]string{"llama": "b1"}
	p.Options = map[string]string{"figures_build": "b1", "figures_digests": "linux-x86_64=files:d1"}
	uses := func(build string) []EngineUse {
		var out []EngineUse
		for _, u := range h.c.engineUses() {
			if u.Engine == "llama" && u.Build == build {
				out = append(out, u)
			}
		}
		return out
	}
	if u := uses("b1"); len(u) != 1 || u[0].Profile != "alpha" || u[0].What != "pinned by its engines field" {
		t.Fatalf("uses of llama/b1 with the twin pinned there: %+v", u)
	}
	// the refresh: the pin and figures_build move together
	p.Engines["llama"] = "b2"
	p.Options["figures_build"] = "b2"
	if u := uses("b1"); len(u) != 0 {
		t.Fatalf("llama/b1 still used after the twin moved to b2: %+v", u)
	}
	if u := uses("b2"); len(u) != 1 {
		t.Fatalf("uses of llama/b2: %+v", u)
	}
}
