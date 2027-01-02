package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A stored document is valid with no section of an older version, and the
// local_node setting is stored, built and round-trips through the YAML import
// (top-level local_node and a logs block).
func TestLocalNodeAndLogsImport(t *testing.T) {
	doc := NewDocument()
	doc.Settings["local_node"] = "host-1"
	c, err := Build(doc, Bootstrap{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if c.LocalNodeName() != "host-1" {
		t.Fatalf("local node %q", c.LocalNodeName())
	}
	f, ok := SettingFieldByKey(ScopeSettings, "local_node")
	if !ok || f.RestartRequired || f.Type != "string" || strings.Contains(f.Description, "fleet") {
		t.Fatalf("schema field %+v %v", f, ok)
	}
	imp, err := ParseYAMLImport([]byte(`
local_node: host-1
logs: {retention_days: 30, max_disk_gib: 50, client_intake: false}
profiles: {}
`), Bootstrap{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if imp.Doc.Settings["local_node"] != "host-1" || imp.Doc.Settings["logs_retention_days"] != 30.0 ||
		imp.Doc.Settings["logs_max_disk_gib"] != 50.0 || imp.Doc.Settings["logs_client_intake"] != false {
		t.Fatalf("settings %v", imp.Doc.Settings)
	}
	if _, set := imp.Doc.Settings["logs_enabled"]; set || len(imp.Notes) != 0 {
		t.Fatalf("defaults were written: %v notes %q", imp.Doc.Settings, imp.Notes)
	}
}

// The example configuration files hold no section of an older version, not
// even as a comment.
func TestExampleConfigsHaveNoOldSections(t *testing.T) {
	for _, rel := range []string{"configs/example.yaml", "deploy/seed-config.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			l := strings.TrimLeft(strings.TrimSpace(line), "# ")
			for _, old := range []string{"recovery:", "fleet:", "node_overrides:", "membership:"} {
				if strings.HasPrefix(l, old) {
					t.Errorf("%s: %q is a section or setting of an older version", rel, line)
				}
			}
			if strings.Contains(l, "host.docker.internal") || strings.Contains(l, ":8090") {
				t.Errorf("%s: %q names another service", rel, line)
			}
		}
		imp, err := ParseYAMLImport(b, Bootstrap{}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.Join(imp.Notes, "\n"), "left out") {
			t.Errorf("%s: %q", rel, imp.Notes)
		}
	}
}
