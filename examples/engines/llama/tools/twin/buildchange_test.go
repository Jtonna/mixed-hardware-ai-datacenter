package main

import (
	"strings"
	"testing"
)

// Review 4-1 (fourth round): Go projects with the scheduler's own llama
// (memory.projection.llama_build), so make refuses to record figures for
// a build whose llama the plan was not projected with.
func TestMakeRefusesFiguresOfAnotherLlama(t *testing.T) {
	for _, c := range []struct {
		name, projected, build, says string
	}{
		{"projected with the old llama", "b1", "b2", "the scheduler projects with llama build b1; figures for build b2 (llama b2) cannot be made yet: move the scheduler's llama programs to it first"},
		{"no projection build", "", "b1", "the Go plan names no llama build it projected with"},
		{"projected with the build's llama", "b2", "b2", ""},
		{"a library release of the projected llama", "b1", "b1-lib1234567", ""},
		{"a build whose name starts with the projected one", "b1", "b10", "the scheduler projects with llama build b1; figures for build b10"},
		{"a short commit of the build's", "0123456", "0123456789abcdef", ""},
		{"a short commit of another build", "0123457", "0123456789abcdef", "the scheduler projects with llama build 0123457"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := fleet(t)
			f.llama["b1-lib1234567"] = f.llama["b1"]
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
