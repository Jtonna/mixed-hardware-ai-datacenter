package main

import (
	"strings"
	"testing"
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
