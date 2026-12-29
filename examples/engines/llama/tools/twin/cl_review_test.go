package main

import (
	"strings"
	"testing"
)

// The tests of PR #91's first review round (twin-cl-prereview.md), one
// per item.

// S4: the export and the settings are read at one revision. An edit
// between the two reads makes the tool read both again; a configuration
// that keeps moving fails the read.
func TestSettingsAreReadAtTheExportsRevision(t *testing.T) {
	f, url := fleet(t)
	if code, _, errs := tool(t, "make", "--api", url, "--profiles", "alpha", "--build", "b1", "--apply"); code != 0 {
		t.Fatal(errs)
	}
	f.bumpOnSettings = 1
	code, out, errs := tool(t, "plan", "--api", url, "--profiles", "alpha")
	if code != 0 {
		t.Fatalf("an edit between the reads: exit %d %s", code, errs)
	}
	if res := decode[PlanOut](t, out); res.Revision != f.revision {
		t.Fatalf("the plans say revision %d, the settings read were of %d", res.Revision, f.revision)
	}
	f.bumpOnSettings = 3 // configReads
	code, _, errs = tool(t, "plan", "--api", url, "--profiles", "alpha")
	if code == 0 || !strings.Contains(errs, "the configuration moved while it was read") {
		t.Fatalf("a configuration that keeps moving: exit %d %s", code, errs)
	}
}
