package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// CR-9 review, C: no_auto_nodes has the syntax and matching of exclude_nodes.
func TestNoAutoNodes(t *testing.T) {
	c := mustParse(t, "no_auto_nodes: [\"02:00:00:00:00:AB\", \"laptop-*\"]\ntiers:\n  - match: { local: true }\n    priority: 1\n")
	for _, tt := range []struct {
		id, host string
		want     bool
	}{
		{"02:00:00:00:00:ab", "ps5-zzz", true},
		{"aa:bb", "LAPTOP-2", true},
		{"aa:bb", "ps5-a", false},
	} {
		if got := c.NoAuto(core.NodeID(tt.id), tt.host); got != tt.want {
			t.Errorf("NoAuto(%q,%q) = %v, want %v", tt.id, tt.host, got, tt.want)
		}
	}
	if (&Config{}).NoAuto("x", "y") {
		t.Error("empty list matches nothing")
	}
}

func TestValidateNoAutoNodes_Entries(t *testing.T) {
	for _, tt := range []struct{ name, yaml, want string }{
		{"empty entry", baseHeader + "no_auto_nodes: [\"\"]\n", "empty"},
		{"bad glob", baseHeader + "no_auto_nodes: [\"ps5-[\"]\n", "invalid glob"},
	} {
		err := parseErr(tt.yaml)
		if err == nil || !strings.Contains(err.Error(), "no_auto_nodes") || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

// CR-9 review, C: no_auto_nodes is part of the stored document and of a YAML
// import, and survives the round trip.
func TestNoAutoNodesInTheDocument(t *testing.T) {
	imp, err := ParseYAMLImport([]byte("no_auto_nodes: [laptop-*]\nprofiles: {}\n"), Bootstrap{ModelsDir: "/m"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(imp.Doc.NoAutoNodes) != 1 || imp.Doc.NoAutoNodes[0] != "laptop-*" {
		t.Fatalf("import: %+v", imp.Doc.NoAutoNodes)
	}
	b, _ := json.Marshal(imp.Doc)
	if !strings.Contains(string(b), `"no_auto_nodes":["laptop-*"]`) {
		t.Fatalf("document JSON %s", b)
	}
	doc, _, err := ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Build(doc, Bootstrap{ModelsDir: "/m"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !c.NoAuto("x", "laptop-3") {
		t.Fatalf("built config: %v", c.NoAutoNodes)
	}
	empty, _ := json.Marshal(NewDocument())
	if !strings.Contains(string(empty), `"no_auto_nodes":[]`) {
		t.Fatalf("an empty document must carry an empty list: %s", empty)
	}
}
