package main

import (
	"strings"
	"testing"
)

// make records the build the figures were copied on, with the pin, and
// refuses a build the engine store does not list.
func TestMakeRefusesABuildWithoutDigests(t *testing.T) {
	_, url := fleet(t)
	code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b9")
	if code != exitDiffers || !strings.Contains(errs, "llama build b9 is not in the engine store") {
		t.Fatalf("exit %d: %s", code, errs)
	}
}

// twin plan --figures is the pre-check before a llama build change: exit 1
// for every twin whose recorded figures build is not the build it would
// launch.
func TestPlanFiguresPreCheck(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatalf("make: exit %d: %s", code, errs)
	}
	tw := f.profiles["alpha--script"]
	check := func(name string, want int, says string, args ...string) {
		t.Helper()
		code, out, errs := tool(t, append([]string{"plan", "--figures", "--api", url}, args...)...)
		if code != want || !strings.Contains(errs+out, says) {
			t.Errorf("%s: exit %d, want %d saying %q:\n%s%s", name, code, want, says, out, errs)
		}
	}
	check("the twins match their pins", exitOK, `"ok": true`)
	check("a name not swapped yet", exitDiffers, "alpha is not swapped yet, so it is no twin: ask for alpha--script", "--profiles", "alpha")
	check("a profile without a twin", exitDiffers, "other is kind: llama and has no twin", "--profiles", "other")
	check("a build about to become active does not move a pinned twin", exitOK, `"ok": true`, "--build", "b2")

	tw["engines"] = map[string]any{"llama": "b2"}
	check("a re-pinned twin", exitDiffers, "alpha--script: the figures were made for build b1 (files:d1c on linux-x86_64-cuda), a load would use build b2")

	delete(tw, "engines")
	check("an unpinned twin, the active build", exitOK, "1 twin(s), 0 to make again")
	check("an unpinned twin, another build about to become active", exitDiffers, "a load would use build b2", "--build", "b2")
	f.active = "b2"
	check("an unpinned twin, the active build changed", exitDiffers, "a load would use build b2")

	tw["engines"] = map[string]any{"llama": "b1"}
	opts := tw["options"].(map[string]any)
	delete(opts, "figures_digests")
	check("a twin made by the older tool", exitDiffers, "no build recorded (a twin made by an older twin tool): make the twin again", "--profiles", "alpha--script")
}
