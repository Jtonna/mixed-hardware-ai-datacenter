package config

import "testing"

// Build itself takes the start-only settings from the start configuration,
// also when a document still holds them (its callers take them out first).
func TestBuildTakesStartOnlySettingsFromTheStartConfiguration(t *testing.T) {
	probe := "probe --start"
	for _, c := range []struct {
		name string
		b    Bootstrap
		want string
	}{
		{"set", Bootstrap{LocalProbeCmd: &probe}, probe},
		{"unset", Bootstrap{}, DefaultLocalProbeCmd},
		{"empty", Bootstrap{LocalProbeCmd: new(string)}, ""},
	} {
		doc := NewDocument()
		doc.Settings["local_probe_cmd"] = "probe --document"
		doc.Settings["server_bin"] = "server-of-the-document"
		doc.Settings["local_node"] = "node-of-the-document"
		got, err := Build(doc, c.b, Options{})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.LocalProbeCmd != c.want || got.Defaults.ServerBin != DefaultServerBin {
			t.Errorf("%s: in force %q and %q, want %q and %q", c.name, got.LocalProbeCmd, got.Defaults.ServerBin, c.want, DefaultServerBin)
		}
		if v := SettingValue(got, ScopeSettings, "local_node"); v != "node-of-the-document" {
			t.Errorf("%s: another setting of the document is not used: local_node %v", c.name, v)
		}
	}
}
