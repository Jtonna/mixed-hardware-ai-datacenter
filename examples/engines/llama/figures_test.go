package llama_test

import (
	"maps"
	"sort"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// A twin's figures (device_mib, buffers, device_mib_N) were copied from the
// Go plan of one build's programs. The twin records that build and its
// programs' digests (figures_build, figures_digests, written by twin make
// with the pin); a load of other programs is refused by name, never
// reserved with the old build's figures (llama.star check_figures).

// figuresOf are the figures options of a twin made on e: what twin make
// records, in the form a role's digest takes (Engine.DigestFor).
func figuresOf(e script.Engine) map[string]string {
	plats := make([]string, 0, len(e.Platforms))
	for p := range e.Platforms {
		plats = append(plats, p)
	}
	sort.Strings(plats)
	parts := make([]string, len(plats))
	for i, p := range plats {
		parts[i] = p + "=" + e.DigestFor(p)
	}
	return map[string]string{"figures_build": e.Build, "figures_digests": strings.Join(parts, ",")}
}

// builtOn is the llama engine as build name with program digest d on every
// platform (d "": no digests, the build's name stands for them).
func builtOn(t *testing.T, name, d string) script.Engine {
	e := llamaEngine(t)
	e.Build = name
	if d != "" {
		e.Digests = map[string]string{}
		for p := range e.Platforms {
			e.Digests[p] = d + "-" + p
		}
	}
	return e
}

const remake = "make the twin again"

func TestFiguresRefuseAnotherBuild(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	b1, b2, b1lib := builtOn(t, "b1", "d1"), builtOn(t, "b2", "d2"), builtOn(t, "b1-lib7777777", "d1")
	for _, c := range []struct {
		name string
		made *script.Engine // nil: nothing recorded (a twin of the older tool)
		load script.Engine  // the build the profile pins and the load runs
		says string         // "": loads
	}{
		{"the same build loads", &b1, b1, ""},
		{"a library-only re-pin loads (the same programs)", &b1, b1lib, ""},
		{"a re-pinned build refuses", &b1, b2, "the twin's figures were made for build b1 (files:d1-linux-x86_64-cuda on linux-x86_64-cuda), this load uses build b2 (files:d2-linux-x86_64-cuda): " + remake},
		{"the remade twin loads", &b2, b2, ""},
		{"a twin with no recorded build refuses", nil, b1, "record no build they were copied on (a twin made by an older twin tool): " + remake},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := singleOptions(p, 6000)
			delete(opts, "build")
			delete(opts, "figures_build")
			delete(opts, "figures_digests")
			if c.made != nil {
				maps.Copy(opts, figuresOf(*c.made))
			}
			pl, err := script.Run(t.Context(), singleScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: opts,
				Engines: map[string]string{"llama": c.load.Build}}, &scriptHost{nodes: facts, eng: c.load}, script.Limits{})
			switch {
			case c.says == "" && err != nil:
				t.Fatal(err)
			case c.says == "" && pl.Roles[0].Build != c.load.Build:
				t.Fatalf("build %s", pl.Roles[0].Build)
			case c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)):
				t.Fatalf("got %v, want a refusal saying %q", err, c.says)
			}
		})
	}
}

// split.star checks every node's platform the same way.
func TestSplitFiguresRefuseAnotherBuild(t *testing.T) {
	p, s := splitProfile(t)
	_, _, facts, _ := splitFleet(s, true)
	b1, b2 := builtOn(t, "b1", "d1"), builtOn(t, "b2", "d2")
	for _, c := range []struct {
		made *script.Engine
		load script.Engine
		says string
	}{
		{&b1, b1, ""},
		{&b1, b2, "the twin's figures were made for build b1"},
		{&b2, b2, ""},
		{nil, b1, remake},
	} {
		opts := splitOptions(p, s, 40)
		delete(opts, "figures_build")
		delete(opts, "figures_digests")
		if c.made != nil {
			maps.Copy(opts, figuresOf(*c.made))
		}
		opts["build"] = c.load.Build
		_, err := script.Run(t.Context(), splitScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: opts},
			&scriptHost{nodes: facts, eng: c.load}, script.Limits{})
		if (c.says == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.says)) {
			t.Errorf("made %v, load %s: got %v, want %q", c.made != nil, c.load.Build, err, c.says)
		}
	}
}

// A script that follows the engine's active build (no pin) is held to the
// same rule: when the active build changes, check_figures refuses until
// the twin is made again. single.star and split.star refuse an unpinned
// twin outright; this is the library's own rule for any script.
func TestFiguresFollowTheActiveBuild(t *testing.T) {
	_, _, facts, _ := singleFleet()
	src := `load("@llama//llama.star", "check_figures")

def plan(req, fleet):
    e = engine("llama")
    n = fleet.node("node-a")
    check_figures(req.options, e, [n.platform])
    return plan([role(n.id, e, program = "llama-server", args = ["--port", PORT], needs = mem(device_mib = 1))], api = "chat")
`
	b1, b2 := builtOn(t, "b1", "d1"), builtOn(t, "b2", "d2")
	opts := figuresOf(b1)
	if _, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Options: opts}, &scriptHost{nodes: facts, eng: b1}, script.Limits{}); err != nil {
		t.Fatalf("active b1, made on b1: %v", err)
	}
	_, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Options: opts}, &scriptHost{nodes: facts, eng: b2}, script.Limits{})
	if err == nil || !strings.Contains(err.Error(), "made for build b1") || !strings.Contains(err.Error(), "this load uses build b2") {
		t.Fatalf("active b2, made on b1: got %v, want a refusal", err)
	}
	if _, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Options: figuresOf(b2)}, &scriptHost{nodes: facts, eng: b2}, script.Limits{}); err != nil {
		t.Fatalf("active b2, remade on b2: %v", err)
	}
}
