package main

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
)

// twin plan --figures is the pre-check before a llama build change: exit 1
// for every profile whose recorded figures build is not the build it would
// launch.
func TestPlanFiguresPreCheck(t *testing.T) {
	f, url := fleet(t)
	p := f.profiles["alpha"]
	check := func(name string, want int, says string, args ...string) {
		t.Helper()
		code, out, errs := tool(t, append([]string{"plan", "--figures", "--api", url}, args...)...)
		if code != want || !strings.Contains(errs+out, says) {
			t.Errorf("%s: exit %d, want %d saying %q:\n%s%s", name, code, want, says, out, errs)
		}
	}
	check("the profiles match their pins", exitOK, "1 profile(s), 0 to measure again")
	check("a profile without figures", exitDiffers, "other: no figures recorded", "--profiles", "other")
	f.profiles["old"] = map[string]any{"model": "example.gguf"}
	check("no script profile", exitDiffers, "old: kind llama, not script", "--profiles", "old")
	check("a build about to become active does not move a pinned profile", exitOK, `"ok": true`, "--build", "b2")

	p["engines"] = map[string]any{"llama": "b2"}
	check("a re-pinned profile", exitDiffers, "alpha: the figures were made for build b1 (files:d1c on linux-x86_64-cuda), a load would use build b2")

	delete(p, "engines")
	check("an unpinned profile, the active build", exitOK, "1 profile(s), 0 to measure again")
	check("an unpinned profile, another build about to become active", exitDiffers, "a load would use build b2", "--build", "b2")
	f.active = "b2"
	check("an unpinned profile, the active build changed", exitDiffers, "a load would use build b2")

	p["engines"] = map[string]any{"llama": "b1"}
	delete(obj(p["options"]), "figures_digests")
	check("a build without its digests", exitDiffers, "alpha: no figures recorded")
}

// A value of engine_settings.llama that is not the one in the CL table of a
// profile without figures_for is listed loudly, and changes no exit code.
func TestPlanFiguresListsChangedSettings(t *testing.T) {
	f, url := fleet(t)
	p := f.profiles["alpha"]
	check := func(name string, warns bool, says ...string) {
		t.Helper()
		code, out, errs := tool(t, "plan", "--figures", "--api", url)
		if code != exitOK || strings.Contains(errs, "WARNING") != warns || strings.Contains(out, "changed_settings") != warns {
			t.Errorf("%s: exit %d, want 0 and a warning: %v\n%s%s", name, code, warns, out, errs)
		}
		for _, x := range says {
			if !strings.Contains(errs, x) {
				t.Errorf("%s: no %q in\n%s", name, x, errs)
			}
		}
	}
	check("no engine settings", false)
	llama := map[string]any{"worker_model_dir": true, "ctx_checkpoints": 32, "max_other": 5}
	f.engineSettings = map[string]map[string]any{"llama": llama}
	check("the table's values, and a key it does not have", false)
	llama["ctx_checkpoints"], llama["host_no_mmap"] = 7, true
	check("changed", true, "1 profile(s) without figures_for", "alpha: it loads with the values of engine_settings.llama", "run twin figures alpha --apply",
		"ctx_checkpoints: 32 in the profile's CL table, 7 in engine_settings.llama", "host_no_mmap: false in the profile's CL table, true in", "0 to measure again")
	script := str(p["script"])
	// a script from before figures_for: twin figures alone does not help
	p["script"] = strings.ReplaceAll(script, `"figures_for"`, `"figures_of"`)
	check("an old script", true, "alpha: it loads with", "its script is from before figures_for", "every value of its CL table is in engine_settings.llama",
		"replace the script with the committed one, then run twin figures alpha --apply")
	if _, _, errs := tool(t, "plan", "--figures", "--api", url); strings.Contains(errs, "ONE save") {
		t.Errorf("a pin with the tool's library is to be moved:\n%s", errs)
	}
	// and the build it pins has an older library, without figures_for
	f.libs["b1"] = strings.ReplaceAll(lib.Llama, "figures_for", "figures_of")
	check("an old script on an older library", true, "in ONE save, put in the committed script AND pin a build with this tool's library, then run twin figures alpha --apply",
		"the build it loads now, b1, does not have it: llama build b1 carries lib/llama.star sha256")
	p["script"] = script
	check("a script of now on an older library", true, "run twin figures alpha --build <a build with this tool's library> --apply (the build it loads now, b1,")
	delete(f.libs, "b1")
	// without a pin, twin figures needs --build
	pin := p["engines"]
	delete(p, "engines")
	check("no pin", true, "run twin figures alpha --build b1 --apply")
	p["script"] = strings.ReplaceAll(script, `"figures_for"`, `"figures_of"`)
	check("no pin, an old script", true, "in ONE save, put in the committed script AND pin a build", "it pins no build, and the committed script refuses that")
	p["engines"], p["script"] = pin, script
	// the library could not be read: no advice about the pin
	f.fault = func(call string) string {
		if call == "GET /api/engines/llama/b1" {
			return "500"
		}
		return ""
	}
	check("the build cannot be read", true, "could not check which library this build (b1) carries: run this again")
	if _, _, errs := tool(t, "plan", "--figures", "--api", url); strings.Contains(errs, "--build") || strings.Contains(errs, "pin a build") {
		t.Errorf("advice about the pin on a build that could not be read:\n%s", errs)
	}
	f.fault = nil
	if _, _, errs := tool(t, "plan", "--figures", "--api", url); strings.Contains(errs, "replace the script") {
		t.Errorf("a script that knows figures_for is to be replaced:\n%s", errs)
	}
	llama["ctx_checkpoints"] = "32"
	check("a value of the wrong type", true, "alpha: the library REFUSES every load of it",
		`ctx_checkpoints: 32 in the profile's CL table, "32" in engine_settings.llama (setting ctx_checkpoints is 32, not a whole number)`)
	llama["ctx_checkpoints"] = 7
	p["script"] = strings.Replace(script, "cl = cluster_settings(CL)", "cl = CL", 1)
	check("a script that does not read them", true, "alpha: its script does not read engine_settings.llama", "ctx_checkpoints: 32 in")
	p["script"] = "def plan(req, fleet):\n    fail(\"no\")\n"
	check("a script without a table", true, "alpha: its settings could not be compared with engine_settings.llama")
	p["script"] = script
	obj(p["options"])["figures_for"] = "0123456789abcdef"
	check("figures that record their inputs: the load checks them", false)
}
