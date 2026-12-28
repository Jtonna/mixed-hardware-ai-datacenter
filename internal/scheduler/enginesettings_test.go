package scheduler

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// R3: engine_settings reach the script (engine_settings(name)), and a
// change of an engine's settings (by an import) while a request waits
// makes a plan that read them run again, the same as a profile edit does (applyConfig,
// settingsChanged). A loaded instance is not marked stale by it, the same
// as for any other setting (staleProfile compares the profile only).

// setEngineSettings applies what an import of a document whose
// engine_settings.<e> is the JSON object js gives the scheduler (cfgsvc
// Import, then Apply of the snapshot config.Build makes of the stored
// document): the document is decoded from JSON as an import body is,
// built, and its engine_settings applied as a new snapshot.
func (h *harness) setEngineSettings(e string, js string) {
	h.t.Helper()
	doc := config.NewDocument()
	for k, v := range h.cfg.EngineSettings {
		doc.EngineSettings[k] = maps.Clone(v)
	}
	var kv map[string]any
	if err := json.Unmarshal([]byte(js), &kv); err != nil {
		h.t.Fatalf("%v", err)
	}
	doc.EngineSettings[e] = kv
	b, _ := json.Marshal(doc)
	parsed, err := config.ParseDocument(b)
	if err != nil {
		h.t.Fatalf("%v", err)
	}
	built, err := config.Build(parsed, config.Bootstrap{ModelsDir: "/m"}, config.Options{FileExists: func(string) bool { return true }})
	if err != nil {
		h.t.Fatalf("%v", err)
	}
	nc := *h.cfg
	nc.EngineSettings = built.EngineSettings
	h.cfg = &nc
	h.step(evConfig{cfg: &nc})
}

// settingsScript is scriptOn("d", ...) whose device need is
// engine_settings("fake")["dev"] (2000 when unset).
func settingsScript() string {
	return strings.Replace(scriptOn("d", "chat", 2000, 2000, "on_demand"), "device_mib = 2000",
		`device_mib = engine_settings("fake").get("dev", 2000)`, 1)
}

func TestScriptEngineSettings_ReachTheScript(t *testing.T) {
	h, _ := scriptHarness(t)
	h.cfg.EngineSettings = map[string]map[string]any{"fake": {"dev": int64(1700)}}
	h.scripted("s", settingsScript())
	h.viewChanged()
	h.request("s")
	h.settleAll()
	if _, dev := launched(t, h, "s"); dev != 1700 {
		t.Fatalf("device need %d, want engine_settings' 1700", dev)
	}
	if got := h.c.insts["s"].script.plan.SettingsRead; len(got) != 1 || got[0] != "fake" {
		t.Fatalf("SettingsRead %v", got)
	}
	// the request's copy is not the configuration's map
	req := scriptRequestOf(h.cfg.Profiles["s"], h.cfg)
	req.EngineSettings["fake"]["dev"] = int64(1)
	if h.cfg.EngineSettings["fake"]["dev"] != int64(1700) {
		t.Fatal("the script request shares the configuration's settings map")
	}
}

func TestScriptReplan_EngineSettingsChange(t *testing.T) {
	t.Run("run under way", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", settingsScript())
		h.viewChanged()
		h.holdScripts = true
		h.request("s")
		h.setEngineSettings("fake", `{"dev": 1800}`)
		h.viewChanged()
		if len(h.heldScripts) != 2 {
			t.Fatalf("runs %d, want the script run again", len(h.heldScripts))
		}
		runs := h.heldScripts
		if runs[1].req.EngineSettings["fake"]["dev"] != int64(1800) {
			t.Fatalf("the new run has settings %v", runs[1].req.EngineSettings)
		}
		h.holdScripts, h.heldScripts = false, nil
		h.step(h.runScript(runs[0])) // the old run ends late: ignored
		if len(h.generics) != 0 {
			t.Fatal("the old run's plan launched")
		}
		h.step(h.runScript(runs[1]))
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched device need %d, want the new settings' 1800", dev)
		}
	})
	t.Run("cached plan", func(t *testing.T) {
		h, sv := scriptHarness(t)
		f := sv.facts["d"]
		short := f
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		h.scripted("s", settingsScript())
		h.viewChanged()
		w := h.request("s")
		h.pending(w)
		r := h.entry("s").script
		if r == nil || r.plan == nil || r.plan.Roles[0].Needs.DeviceMiB != 2000 {
			t.Fatalf("no cached plan: %+v", r)
		}
		h.setEngineSettings("fake", `{"dev": 1800}`)
		if r2 := h.entry("s").script; r2 == r || r2 != nil && r2.plan != nil && r2.plan.Roles[0].Needs.DeviceMiB != 1800 {
			t.Fatal("the cached plan survived a change of the settings it read")
		}
		sv.facts["d"] = f
		h.viewChanged()
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched device need %d from the cached plan, want 1800", dev)
		}
	})
	t.Run("another engine's settings keep the cached plan", func(t *testing.T) {
		h, sv := scriptHarness(t)
		short := sv.facts["d"]
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		h.scripted("s", settingsScript())
		h.viewChanged()
		h.pending(h.request("s"))
		r := h.entry("s").script
		if r == nil || r.plan == nil {
			t.Fatal("no cached plan")
		}
		h.setEngineSettings("other", `{"x": true}`)
		if h.entry("s").script != r {
			t.Fatal("a change of an engine the plan did not read dropped it")
		}
		// none and empty are the same: engine_settings returns {} for both
		h.setEngineSettings("fake", `{}`)
		if h.entry("s").script != r {
			t.Fatal("an empty settings map counted as a change")
		}
	})
	t.Run("a run under way and another engine: run again (what it reads is not known yet)", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", settingsScript())
		h.viewChanged()
		h.holdScripts = true
		h.request("s")
		h.setEngineSettings("other", `{"x": true}`)
		h.viewChanged()
		if len(h.heldScripts) != 2 {
			t.Fatalf("runs %d, want 2", len(h.heldScripts))
		}
	})
	// A re-run under way beside a cached plan (scriptPlan keeps the old plan
	// until the new one comes): the old plan read no settings, the run under
	// way does (the script reads them only when a node fact is set). A
	// settings change must drop the run, else it ends with the settings of
	// before the change and its plan launches (pre-review finding 1).
	t.Run("a re-run under way beside a cached plan", func(t *testing.T) {
		h, sv := scriptHarness(t)
		f := sv.facts["d"]
		short := f
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		h.scripted("s", strings.Replace(scriptOn("d", "chat", 2000, 2000, "on_demand"), "device_mib = 2000",
			`device_mib = engine_settings("fake").get("dev", 2000) if "x-read-settings" in fleet.node("d").capabilities else 2000`, 1))
		h.viewChanged()
		h.pending(h.request("s"))
		r := h.entry("s").script
		if r == nil || r.plan == nil || len(r.plan.SettingsRead) != 0 {
			t.Fatalf("want a cached plan that read no settings: %+v", r)
		}
		short.Capabilities = append(slices.Clone(short.Capabilities), "x-read-settings")
		sv.facts["d"] = short
		h.holdScripts = true
		h.advance(scriptReplan + time.Second)
		h.viewChanged()
		if r := h.entry("s").script; len(h.heldScripts) != 1 || r == nil || !r.running || r.plan == nil {
			t.Fatalf("want one re-run under way beside the cached plan: runs %d, %+v", len(h.heldScripts), r)
		}
		h.setEngineSettings("fake", `{"dev": 1800}`)
		h.viewChanged()
		if len(h.heldScripts) != 2 {
			t.Fatalf("runs %d, want the run under way dropped and the script run again", len(h.heldScripts))
		}
		runs := h.heldScripts
		h.holdScripts, h.heldScripts = false, nil
		h.step(h.runScript(runs[0])) // read the settings of before the change: ignored
		h.step(h.runScript(runs[1]))
		sv.facts["d"] = func() EngineNodeFacts { g := f; g.Capabilities = short.Capabilities; return g }()
		h.viewChanged()
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched device need %d, want the new settings' 1800", dev)
		}
	})
}

// Mirrors kind llama: a settings change does not mark a loaded instance
// stale; it keeps its plan until its next load.
func TestScriptEngineSettings_LoadedInstanceNotStale(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", settingsScript())
	h.viewChanged()
	h.request("s")
	h.settleAll()
	in := h.c.insts["s"]
	if in == nil || in.script == nil {
		t.Fatal("not loaded")
	}
	h.setEngineSettings("fake", `{"dev": 1800}`)
	if h.c.staleProfile(h.c.insts["s"]) {
		t.Fatal("an engine settings change marked the loaded instance stale")
	}
	if h.c.insts["s"].script.plan.Roles[0].Needs.DeviceMiB != 2000 {
		t.Fatal("the loaded instance's plan changed")
	}
}

// setTierLink applies a configuration whose tiers give node id the link
// speed mbs, and the node view that follows from it (the pool reads the
// tiers of the snapshot in force).
func (h *harness) setTierLink(id string, mbs float64) {
	h.t.Helper()
	nc := *h.cfg
	nc.Tiers = []config.TierRule{{Match: config.Match{Hostname: id}, Tier: core.Tier{Priority: 2, HeadroomMiB: 200, LinkMBs: mbs}},
		{Match: config.Match{Hostname: "*"}, Tier: core.Tier{Priority: 1, HeadroomMiB: 1000, LinkMBs: 11}}}
	n := h.view.nodes[core.NodeID(id)]
	n.LinkMBs = mbs
	h.view.nodes[core.NodeID(id)] = n
	h.cfg = &nc
	h.step(evConfig{cfg: &nc})
}

// linkScript is scriptOn("d", ...) whose device need depends on node d's
// link_mbs (1800 above 50 MB/s, else 2000) when reads, else 2000.
func linkScript(reads bool) string {
	need := "2000"
	if reads {
		need = `1800 if fleet.node("d").link_mbs > 50 else 2000`
	}
	return strings.Replace(scriptOn("d", "chat", 2000, 2000, "on_demand"), "device_mib = 2000", "device_mib = "+need, 1)
}

// An edit of a tier's link_mb_s drops a waiting request's plan that read
// link_mbs, as a settings change does (applyConfig, linkChanged); a plan
// that did not read it is kept; a loaded instance is not touched
// (pre-review nice-to-have 1: before, the plan kept the old link's figures
// until its next re-run, or for as long as its entry held a claim).
func TestScriptReplan_TierLinkChange(t *testing.T) {
	t.Run("cached plan that read link_mbs", func(t *testing.T) {
		h, sv := scriptHarness(t)
		f := sv.facts["d"]
		short := f
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		h.scripted("s", linkScript(true))
		h.viewChanged()
		h.pending(h.request("s"))
		r := h.entry("s").script
		if r == nil || r.plan == nil || !r.plan.LinkRead || r.plan.Roles[0].Needs.DeviceMiB != 2000 {
			t.Fatalf("want a cached plan that read link_mbs: %+v", r)
		}
		h.setTierLink("d", 110)
		if r2 := h.entry("s").script; r2 == r || r2 != nil && r2.plan != nil && r2.plan.Roles[0].Needs.DeviceMiB != 1800 {
			t.Fatal("the cached plan survived a change of the link speed it read")
		}
		sv.facts["d"] = f
		h.viewChanged()
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched device need %d, want 1800 from the new link", dev)
		}
	})
	t.Run("cached plan that did not read it is kept", func(t *testing.T) {
		h, sv := scriptHarness(t)
		short := sv.facts["d"]
		short.MemAvailableMiB = 1500
		sv.facts["d"] = short
		h.scripted("s", linkScript(false))
		h.viewChanged()
		h.pending(h.request("s"))
		r := h.entry("s").script
		if r == nil || r.plan == nil || r.plan.LinkRead {
			t.Fatalf("want a cached plan that did not read link_mbs: %+v", r)
		}
		h.setTierLink("d", 110)
		if h.entry("s").script != r {
			t.Fatal("a link change dropped a plan that did not read link_mbs")
		}
		h.setEngineSettings("other", `{"x": true}`) // tiers unchanged: no link change
		if h.entry("s").script != r {
			t.Fatal("a configuration change without a tier change dropped the plan")
		}
	})
	t.Run("a run under way", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", linkScript(true))
		h.viewChanged()
		h.holdScripts = true
		h.request("s")
		h.setTierLink("d", 110)
		h.viewChanged()
		if len(h.heldScripts) != 2 {
			t.Fatalf("runs %d, want the script run again", len(h.heldScripts))
		}
		runs := h.heldScripts
		h.holdScripts, h.heldScripts = false, nil
		h.step(h.runScript(runs[0])) // made with the old link: ignored
		h.step(h.runScript(runs[1]))
		h.settleAll()
		if _, dev := launched(t, h, "s"); dev != 1800 {
			t.Fatalf("launched device need %d, want 1800 from the new link", dev)
		}
	})
	t.Run("a loaded instance is not touched", func(t *testing.T) {
		h, _ := scriptHarness(t)
		h.scripted("s", linkScript(true))
		h.viewChanged()
		h.request("s")
		h.settleAll()
		in := h.c.insts["s"]
		if in == nil || in.script == nil || !in.script.plan.LinkRead {
			t.Fatal("not loaded")
		}
		h.setTierLink("d", 110)
		h.viewChanged()
		if h.c.insts["s"] != in || h.c.staleProfile(in) || in.script.plan.Roles[0].Needs.DeviceMiB != 2000 {
			t.Fatal("a link change touched the loaded instance")
		}
	})
}

// link_mbs in the node facts is the node's tier link speed, the figure the
// Go path sizes load timeouts with (lifecycle.go RemoteShares); 0 when the
// tier gives none.
func TestScriptNodes_LinkMBs(t *testing.T) {
	h, _ := scriptHarness(t)
	h.view.nodes["d"] = func() core.Node { n := h.view.nodes["d"]; n.LinkMBs = 0; return n }()
	h.viewChanged()
	got := map[string]float64{}
	for _, f := range h.c.scriptNodes() {
		got[f.ID] = f.LinkMBs
	}
	if got["a"] != 11 || got["d"] != 0 {
		t.Fatalf("link_mbs %v, want a 11 (its tier), d 0 (unknown)", got)
	}
}
