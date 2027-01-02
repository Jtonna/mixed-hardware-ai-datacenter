package api

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// The reason text of a forced node outside the pool is stored in both
// wordings, so the UI reads both.
func TestUIForcedNodeReasonReadsBothWordings(t *testing.T) {
	if r := uiText(t, "core/reasons.js"); !strings.Contains(r, `is not in the (fleet view|pool)$/i`) {
		t.Error("core/reasons.js does not read both wordings of a forced node that is not in the view")
	}
}

// Every section of the settings schema has a card on the Settings screen (a
// section without one hides its settings).
func TestUISettingsSectionsAreShown(t *testing.T) {
	text := uiText(t, uiNextDir+"views/settings.js")
	shown := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^  \['([a-z]+)', '`).FindAllStringSubmatch(text, -1) {
		shown[m[1]] = true
	}
	for _, f := range config.SettingFields(config.ScopeSettings) {
		if !shown[f.Section] {
			t.Errorf("next/views/settings.js has no section %q, so %s is not shown", f.Section, f.Key)
		}
	}
}

// The connection facts and the About screen say where the nodes come from.
func TestUINodesComeFromAgents(t *testing.T) {
	if s := uiText(t, uiNextDir+"core/shell.js"); !strings.Contains(s, "return { dot: '', title: 'Live', note: 'Nodes come from agent registrations' };") {
		t.Error("next/core/shell.js: the connection note is gone")
	}
	if s := uiText(t, "views/about.js"); !strings.Contains(s, "h('dt', 'Nodes'), h('dd', 'From agent registrations") {
		t.Error("views/about.js: the nodes row is gone")
	}
}
