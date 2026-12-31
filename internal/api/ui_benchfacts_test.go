package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/benchspec"
)

// Planned or blocked suites in the web UI: these tests read the embedded
// files, and check that every key the UI reads is one the server writes.

func jsonKeys(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A planned or blocked group is listed with its status and reason, and its
// panel says it cannot run until that is settled (the run buttons are not
// on these pages yet: slice 6).
func TestUIPlannedSuites(t *testing.T) {
	doc, list := jsonKeys(t, benchspec.Suite{ID: "s", Status: benchspec.SuitePlanned, Reason: "r"}), uiText(t, uiNextDir+"views/bench/list.js")
	for _, k := range []string{"status", "reason"} {
		if !strings.Contains(doc, `"`+k+`"`) || !strings.Contains(list, k) {
			t.Errorf("a suite's %q: written %s", k, doc)
		}
	}
	for file, wants := range map[string][]string{
		uiNextDir + "views/bench/list.js": {"g.status === 'planned' ? 'planned: ' + (g.reason || 'not ready')", "'blocked: ' + (g.reason || 'cannot run')",
			"`This group is ${g.status}: ${g.reason || 'no reason given'}. It cannot run until that is settled.`"},
	} {
		text := uiText(t, file)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}
