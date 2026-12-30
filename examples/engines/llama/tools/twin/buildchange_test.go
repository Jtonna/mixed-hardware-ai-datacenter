package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Review 4-1 (fourth round): Go projects with the scheduler's own llama
// (memory.projection.llama_build), so make refuses to record figures for
// a build whose llama the plan was not projected with.
func TestMakeRefusesFiguresOfAnotherLlama(t *testing.T) {
	for _, c := range []struct {
		name, projected, build, says string
	}{
		{"projected with the old llama", "b1", "b2", "the scheduler projects with llama build b1; figures for build b2 (llama b2) cannot be made yet: move the scheduler's llama programs to it first"},
		{"no projection build", "", "b1", "run POST /api/projection for alpha (body {\"model\": \"alpha\"}; it loads nothing)"},
		{"projected with the build's llama", "b2", "b2", ""},
		{"a library release of the projected llama", "b1", "b1-lib1234567", ""},
		// only a trailing "-lib<hex>" is a library release's suffix
		{"a name with -lib inside", "b1", "b1-libfix-lib1234567", "the scheduler projects with llama build b1; figures for build b1-libfix-lib1234567 (llama b1-libfix)"},
		{"a name with -lib inside, projected", "b1-libfix", "b1-libfix-lib1234567", ""},
		{"a name ending in -lib and no commit", "b1", "b1-libx", "the scheduler projects with llama build b1; figures for build b1-libx (llama b1-libx)"},
		{"a build whose name starts with the projected one", "b1", "b10", "the scheduler projects with llama build b1; figures for build b10"},
		{"a short commit of the build's", "0123456", "0123456789abcdef", ""},
		{"a short commit of another build", "0123457", "0123456789abcdef", "the scheduler projects with llama build 0123457"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			f.llama["b1-lib1234567"], f.llama["b1-libfix-lib1234567"], f.llama["b1-libx"] = f.llama["b1"], f.llama["b1"], f.llama["b1"]
			f.llama["b10"], f.llama["0123456789abcdef"] = f.llama["b2"], f.llama["b2"]
			obj(obj(f.plans["alpha"]["memory"])["projection"])["llama_build"] = c.projected
			code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", c.build, "--apply")
			switch {
			case c.says != "" && (code != exitDiffers || !strings.Contains(errs, c.says)):
				t.Fatalf("exit %d, want a refusal saying %q: %s", code, c.says, errs)
			case c.says == "" && code != exitOK:
				t.Fatalf("exit %d: %s", code, errs)
			case c.says == "":
				if got := str(obj(f.profiles["alpha--script"]["options"])["figures_build"]); got != c.build {
					t.Fatalf("figures_build %q, want %q", got, c.build)
				}
			}
		})
	}
}

// Reviews 4-1 and 4-2: the llama build change in the documented order, for
// a swapped twin (releases.md "llama build change"). Before the
// scheduler's llama moves, a refresh is refused and the twin keeps loading
// on its old pin; a twin re-pinned by hand refuses; once the scheduler
// projects with the new llama, make --refresh rewrites only the figures,
// their build and the pin, the pre-check passes and the twin loads on the
// new build with the new figures.
func TestBuildChangeOfASwappedTwin(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatalf("make: %d %s", code, errs)
	}
	// the swap, as twin swap writes it
	p, tw := f.profiles["alpha"], f.profiles["alpha--script"]
	f.profiles["alpha"], f.profiles["alpha--llama"] = swapped(p, tw)
	delete(f.profiles, "alpha--script")
	f.plans["alpha--llama"] = goPlan()
	before := maps.Clone(f.profiles["alpha"])

	// 1. B2 is imported (the fake lists it); the scheduler still projects with b1
	code, _, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "alpha", "--build", "b2", "--apply")
	if code != exitDiffers || !strings.Contains(errs, "the scheduler projects with llama build b1") {
		t.Fatalf("refresh before the programs move: exit %d: %s", code, errs)
	}
	if err := twinLoads(t, f.profiles["alpha"], f, "b1"); err != nil {
		t.Fatalf("the twin on its old pin: %v", err)
	}
	repinned := maps.Clone(f.profiles["alpha"])
	repinned["engines"] = map[string]any{"llama": "b2"}
	if err := twinLoads(t, repinned, f, "b2"); err == nil || !strings.Contains(err.Error(), "make the twin again") {
		t.Fatalf("re-pinned by hand: %v, want a refusal", err)
	}

	// 2. the scheduler's llama programs move to b2: Go projects b2's figure
	gp := f.plans["alpha--llama"]
	obj(obj(gp["memory"])["projection"])["llama_build"] = "b2"
	obj(list(obj(gp["memory"])["nodes"])[0])["will_take_mib"] = 7000
	code, out, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "alpha", "--build", "b2", "--apply")
	if code != exitOK {
		t.Fatalf("refresh: exit %d: %s\n%s", code, errs, out)
	}
	now := f.profiles["alpha"]
	opts := obj(now["options"])
	if num, _ := num(opts["device_mib"]); num != 7000 || str(opts["figures_build"]) != "b2" || str(obj(now["engines"])["llama"]) != "b2" {
		t.Fatalf("refreshed: %v", now)
	}
	for _, k := range []string{"description", "stage", "aliases", "script", "kind"} {
		if fmt.Sprint(canon(now[k])) != fmt.Sprint(canon(before[k])) {
			t.Errorf("%s changed: %v -> %v", k, before[k], now[k])
		}
	}
	for k, v := range obj(before["options"]) {
		if !figureOption.MatchString(k) && fmt.Sprint(canon(opts[k])) != fmt.Sprint(canon(v)) {
			t.Errorf("option %s changed: %v -> %v", k, v, opts[k])
		}
	}
	// 3. the pre-check, then the twin loads on b2 with b2's figure
	if code, _, errs := tool(t, "plan", "--figures", "--api", url); code != exitOK {
		t.Fatalf("pre-check: exit %d: %s", code, errs)
	}
	if err := twinLoads(t, now, f, "b2"); err != nil {
		t.Fatalf("the refreshed twin: %v", err)
	}
	// a second refresh changes nothing
	if code, _, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "alpha", "--build", "b2"); code != exitOK || !strings.Contains(errs, "unchanged") {
		t.Fatalf("again: exit %d: %s", code, errs)
	}
}

// A refresh that would change more than the figures is refused: here the
// cluster settings in the script's CL table.
func TestRefreshRefusesOtherChanges(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatalf("make: %d %s", code, errs)
	}
	f.settings["ctx_checkpoints"] = 8
	code, _, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "alpha", "--build", "b1")
	if code != exitDiffers || !strings.Contains(errs, "a refresh changes only the figures, their build and the pin; script would change too") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if code, _, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "beta", "--build", "b1"); code != exitDiffers || !strings.Contains(errs, "no profile beta") {
		t.Fatalf("no such profile: exit %d: %s", code, errs)
	}
}

// twinLoads runs the twin's script as the scheduler would for a load on
// the fake's node-1 with llama build b (the fake's digests), from the
// package's library.
func twinLoads(t *testing.T, body map[string]any, f *fakeAPI, b string) error {
	t.Helper()
	pl, err := runTwin(t, body, f, b)
	if err != nil {
		return err
	}
	if len(pl.Roles) == 0 || pl.Roles[0].Build != b {
		return fmt.Errorf("planned %+v", pl.Roles)
	}
	return nil
}

// runTwin is the plan the twin's script gives there.
func runTwin(t *testing.T, body map[string]any, f *fakeAPI, b string) (script.Plan, error) {
	t.Helper()
	lib, err := os.ReadFile("../../lib/llama.star")
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"llama-server", "rpc-server"}
	e := script.Engine{Name: "llama", Build: b, Runtime: "program", Digests: f.llama[b], Lib: map[string][]byte{"llama.star": lib},
		Platforms: map[string][]string{"linux-x86_64-cuda": files, "linux-x86_64-vulkan": files}}
	opts := map[string]string{}
	for k, v := range obj(body["options"]) {
		switch x := v.(type) {
		case string:
			opts[k] = x
		case bool:
			opts[k] = strconv.FormatBool(x)
		default:
			opts[k] = fmt.Sprint(canon(x))
		}
	}
	pins := map[string]string{}
	for k, v := range obj(body["engines"]) {
		pins[k] = str(v)
	}
	h := &loadHost{e: e, nodes: []script.NodeFacts{{ID: "node-1", Name: "node-1", Platform: "linux-x86_64-cuda", Tier: "gpu",
		FreeDeviceMiB: 24000, FreeRAMMiB: 60000, TotalDeviceMiB: 24576, Capabilities: []string{"generic_launch", "host_launch", "host_device_last"}}}}
	if f.scriptNodes != nil {
		h.nodes = f.scriptNodes
	}
	h.peaks = f.peaks
	return script.Run(context.Background(), str(body["script"]), script.Request{Profile: "alpha", Model: "alpha", Options: opts, Engines: pins}, h, script.Limits{})
}

type loadHost struct {
	e     script.Engine
	nodes []script.NodeFacts
	peaks map[string]string // a node's measured row, whatever the key
}

func (h *loadHost) Measured(key, node, engine, digest string) []byte {
	if r, ok := h.peaks[node]; ok {
		return []byte(r)
	}
	return nil
}

func (h *loadHost) Nodes() []script.NodeFacts { return h.nodes }
func (h *loadHost) Engines() script.Engines   { return h }
func (h *loadHost) Engine(name, build string) (script.Engine, bool) {
	if name != h.e.Name || (build != "" && build != h.e.Build) {
		return script.Engine{}, false
	}
	return h.e, true
}
func (h *loadHost) FileSize(string) (int64, bool) { return 4096 << 20, true }
func (h *loadHost) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	return nil, errors.New("no probes here")
}
