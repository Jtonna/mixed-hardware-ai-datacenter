package scheduler

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// A profile's engines pin through the scheduler's real path: the profile's
// request (scriptRequest), the store adapter (storeEngines) and a real
// engine store holding two builds of one engine whose libraries differ.

const pinTestScript = `load("@toy//which.star", "WHICH")

def plan(req, fleet):
    e = engine("toy")
    return plan([role(fleet.nodes(can_run = e)[0], e, program = "serve", args = ["--lib", WHICH])], api = "chat")
`

// twoBuildStore is a store with toy builds a and b (a active); each build's
// which.star says its own name.
func twoBuildStore(t *testing.T) *enginestore.Dir {
	t.Helper()
	st := enginestore.Open(t.TempDir())
	for _, b := range []string{"a", "b"} {
		src := filepath.Join(t.TempDir(), b)
		if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: b,
			Platforms: map[string]map[string][]byte{"linux-x86_64": {"serve": []byte("serve " + b)}},
			Lib:       map[string][]byte{"which.star": []byte("WHICH = \"" + b + "\"\n")}}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Import(src); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetActive(enginestore.Ref{Engine: "toy", Build: "a"}); err != nil {
		t.Fatal(err)
	}
	return st
}

// planOf runs p's script the way the scheduler does.
func planOf(t *testing.T, st *enginestore.Dir, p *core.Profile) (lib, build string) {
	t.Helper()
	nodes := []script.NodeFacts{{ID: "n1", Name: "n1", Platform: "linux-x86_64", FreeDeviceMiB: 8000, FreeRAMMiB: 8000,
		Capabilities: []string{agentproto.CapGenericLaunch}}}
	pl, err := script.Run(context.Background(), p.Script, scriptRequest(p),
		runHost{nodes: nodes, shared: &probeHost{deps: ScriptDeps{Engines: st}}}, script.Limits{})
	if err != nil {
		t.Fatalf("%s: %v", p.Name, err)
	}
	if len(pl.Roles) != 1 || len(pl.Roles[0].Args) != 2 {
		t.Fatalf("%s: roles %+v", p.Name, pl.Roles)
	}
	return pl.Roles[0].Args[1], pl.Roles[0].Build
}

func TestEnginePin_PinnedProfileKeepsItsBuild(t *testing.T) {
	st := twoBuildStore(t)
	pinned := &core.Profile{Name: "pinned", Kind: core.KindScript, Script: pinTestScript, Engines: map[string]string{"toy": "b"}}
	free := &core.Profile{Name: "free", Kind: core.KindScript, Script: pinTestScript}
	check := func(when string, p *core.Profile, want string) {
		t.Helper()
		if lib, build := planOf(t, st, p); lib != want || build != want {
			t.Errorf("%s, %s: library of %s, programs of %s; want both %s", when, p.Name, lib, build, want)
		}
	}
	check("a active", pinned, "b")
	check("a active", free, "a")
	if err := st.SetActive(enginestore.Ref{Engine: "toy", Build: "b"}); err != nil {
		t.Fatal(err)
	}
	check("b active", free, "b")
	pinned.Engines["toy"] = "a"
	check("b active", pinned, "a")
	// the request carries a copy: a change to the profile after the request
	// was made does not reach a run under way
	req := scriptRequest(pinned)
	pinned.Engines["toy"] = "b"
	if req.Engines["toy"] != "a" {
		t.Fatalf("the request shares the profile's map: %v", req.Engines)
	}
	if r := scriptRequest(free); r.Engines != nil {
		t.Fatalf("a profile without a pin gives a request without one: %v", r.Engines)
	}
}

// A pinned build is a use of it for as long as the profile says so, loaded
// or not, so the store refuses to remove it.
func TestEngineUses_ProfilePin(t *testing.T) {
	h, _ := scriptHarness(t)
	p := h.scripted("twin", scriptOn("a", "chat", 4000, 500, "on_demand"))
	p.Engines = map[string]string{"fake": "b1", "other": "x9"}
	h.scripted("free", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.viewChanged()
	want := []EngineUse{
		{Engine: "fake", Build: "b1", Profile: "twin", What: "pinned by its engines field"},
		{Engine: "other", Build: "x9", Profile: "twin", What: "pinned by its engines field"},
	}
	if u := h.c.engineUses(); !slices.Equal(u, want) {
		t.Fatalf("uses %+v, want %+v", u, want)
	}
	// a load adds its instance beside the pin
	h.request("twin")
	u := h.c.engineUses()
	if len(u) != 3 || u[0].What != "instance starting" || u[1] != want[0] {
		t.Fatalf("with the instance: %+v", u)
	}
	// a pin on a profile of another kind means nothing (config refuses it)
	h.cfg.Profiles["llama-like"] = &core.Profile{Name: "llama-like", Kind: core.KindLlama, Engines: map[string]string{"fake": "b2"}}
	for _, x := range h.c.engineUses() {
		if x.Profile == "llama-like" {
			t.Fatalf("a non-script profile's pin counted: %+v", x)
		}
	}
}

// The plan check shows the pin beside the plan.
func TestEnginePin_PlanCheckShowsThePin(t *testing.T) {
	h, _ := scriptHarness(t)
	p := h.scripted("twin", scriptOn("a", "chat", 4000, 500, "on_demand"))
	p.Engines = map[string]string{"fake": "b1"}
	h.viewChanged()
	pl, err := script.Run(context.Background(), p.Script, scriptRequest(p), runHost{nodes: h.c.scriptNodes(), shared: testScriptHost}, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	r := h.c.scriptDryPlan(p, &pl, nil, 0)
	if r.Script == nil || r.Script.Engines["fake"] != "b1" {
		t.Fatalf("plan check: %+v", r.Script)
	}
	r = h.c.scriptDryPlan(p, nil, &script.Error{Kind: script.KindInvalid, Msg: "x"}, 0)
	if r.Script == nil || r.Script.Engines["fake"] != "b1" {
		t.Fatalf("plan check of a failed run: %+v", r.Script)
	}
}
