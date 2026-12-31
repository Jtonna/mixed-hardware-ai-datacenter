package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
)

// captured is a capture of alpha as it is loaded now.
func captured(t *testing.T, f *fakeAPI, url string) (*Capture, int, string) {
	t.Helper()
	f.insts["alpha"] = f.instance("alpha", serverCmd)
	file := filepath.Join(t.TempDir(), "a.cap")
	code, _, errs := tool(t, "capture", "--api", url, "--profile", "alpha", "--out", file)
	c, _ := readCapture(file)
	return c, code, errs
}

// The export and the settings are read at one revision. An edit between the
// two reads makes the tool read both again; a configuration that keeps moving
// fails the read.
func TestSettingsAreReadAtTheExportsRevision(t *testing.T) {
	f, url := fleet(t)
	f.bumpOnSettings = 1
	c, code, errs := captured(t, f, url)
	if code != 0 || c.CL.Revision != f.revision {
		t.Fatalf("an edit between the reads: exit %d %s", code, errs)
	}
	f.bumpOnSettings = configReads
	if _, code, errs = captured(t, f, url); code == 0 || !strings.Contains(errs, "the configuration moved while it was read") {
		t.Fatalf("a configuration that keeps moving: exit %d %s", code, errs)
	}
}

// A capture says how the table its profile runs on differs from the settings,
// in the file and on the terminal.
func TestCaptureChecksTheTable(t *testing.T) {
	f, url := fleet(t)
	if c, code, errs := captured(t, f, url); code != 0 || c.CL == nil || len(c.CL.Drift) != 0 || c.CL.Error != "" {
		t.Fatalf("as made: exit %d %+v: %s", code, c.CL, errs)
	}
	f.settings["worker_model_dir"] = false
	c, code, errs := captured(t, f, url)
	if code != 0 || len(c.CL.Drift) != 1 || c.CL.Drift[0].Key != "worker_model_dir" || !strings.Contains(errs, "CL worker_model_dir: changed since the table was written (settings false, twin true") {
		t.Fatalf("after the change: exit %d %+v: %s", code, c.CL, errs)
	}
}

// engine_settings.llama counts before the cluster settings, and a setting that
// neither has is the table's alone: no difference.
func TestCaptureChecksTheTableAgainstTheEngineSettings(t *testing.T) {
	f, url := fleet(t)
	f.engineSettings = map[string]map[string]any{"llama": {"worker_model_dir": true, "ctx_checkpoints": 7}, "other": {"x": 1}}
	f.settings = map[string]any{"max_pool": 4, "worker_model_dir": false}
	if c, code, errs := captured(t, f, url); code != 0 || c.CL == nil || len(c.CL.Drift) != 0 || c.CL.Error != "" {
		t.Fatalf("exit %d %+v: %s", code, c.CL, errs)
	}
	p := f.profiles["alpha"] // a script that does not read them stays on its table
	p["script"] = strings.Replace(str(p["script"]), "cl = cluster_settings(CL)", "cl = CL", 1)
	c, code, errs := captured(t, f, url)
	if code != 0 || len(c.CL.Drift) != 1 || !strings.Contains(errs, "CL ctx_checkpoints: changed since the table was written (settings 7, twin 32") {
		t.Fatalf("exit %d %+v: %s", code, c.CL, errs)
	}
}

// The library checked is that of the build the profile launches: its pin, else
// the old build option, else the active build. Another one than the tool's own
// cannot be checked, and the capture says that.
func TestTheLibraryCheckedIsTheLaunchBuilds(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(f *fakeAPI, p map[string]any)
		says string
	}{
		{"the pin", func(f *fakeAPI, _ map[string]any) { f.active = "b2" }, ""},
		{"the build option", func(f *fakeAPI, p map[string]any) {
			delete(p, "engines")
			obj(p["options"])["build"] = "b2"
		}, "llama build b2 carries"},
		{"the active build", func(f *fakeAPI, p map[string]any) {
			delete(p, "engines")
			f.active = "b2"
		}, "llama build b2 carries lib/llama.star sha256 " + sha(lib.Llama+"#")},
		{"no build", func(f *fakeAPI, p map[string]any) {
			delete(p, "engines")
			f.active = ""
		}, "no llama build"},
		{"a build not in the store", func(f *fakeAPI, _ map[string]any) { delete(f.llama, "b1") }, "llama build b1 is not in the engine store"},
		{"a build without the library", func(f *fakeAPI, _ map[string]any) { f.libs["b1"] = "" }, "llama build b1 carries no lib/llama.star"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			f.libs["b2"] = lib.Llama + "#"
			c.edit(f, f.profiles["alpha"])
			got, code, errs := captured(t, f, url)
			if code != 0 || c.says == "" && got.CL.Error != "" || !strings.Contains(got.CL.Error, c.says) || !strings.Contains(errs, c.says) {
				t.Fatalf("exit %d, %+v, want %q: %s", code, got.CL, c.says, errs)
			}
		})
	}
}

// The one added route is one build of the llama engine, read only: nothing
// under it, beside it or above it.
func TestTheEngineBuildRouteMatchesOneBuild(t *testing.T) {
	if !allowed("GET", "/api/engines/llama/b1-lib0a1b2c3") {
		t.Error("the route is refused")
	}
	for _, r := range [][2]string{{"DELETE", "/api/engines/llama/b1"}, {"POST", "/api/engines/llama/b1"}, {"GET", "/api/engines/sdcpp/b1"},
		{"GET", "/api/engines/llama/"}, {"GET", "/api/engines/llama"}, {"GET", "/api/engines/llama/b1/activate"}, {"GET", "/api/engines/llama/.."},
		{"GET", "/api/engines/llama/."}, {"GET", "/api/engines/llama/b1?x=1"}, {"GET", "/api/engines/llama/b1#x"}, {"GET", "/api/engines/llama/{build}"}} {
		if allowed(r[0], r[1]) {
			t.Errorf("%s %s is allowed", r[0], r[1])
		}
	}
}
