package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// liveForm is the old sections and setting of a stored document as a
// scheduler of the last releases wrote them: membership agents, no
// local_node, a full fleet section and a recovery section that is off.
const liveForm = `{
  "settings": {"membership": "agents", "queue_timeout": "90s"},
  "tiers": [{"match": {"local": true}, "priority": 1, "headroom_mib": 256}],
  "profiles": {"m": {"kind": "command", "cmd": "a --port ${PORT}", "needs_mib": 10}},
  "exclude_nodes": [], "no_auto_nodes": ["host-1"], "node_overrides": {},
  "recovery": {"enabled": false, "actions": ["restart_rpc_server"], "min_interval": "2m0s"},
  "fleet": {"url": "http://192.0.2.1:8090", "local_node": "host-1", "stale_after": "1m0s"}
}`

// Every way a stored document may still hold what an older version had:
// reading and building never fail, nothing of it is unknown (so a write needs
// no force), the names for the warning at start, and the node name of the
// scheduler's own machine. The rows are those of the table of what must hold
// for stored data.
func TestStoredDocumentWithOldSections(t *testing.T) {
	doc := func(settings, sections string) string {
		if sections != "" {
			sections = ", " + sections
		}
		return `{"settings": {` + settings + `}, "profiles": {"m": {"kind": "command", "cmd": "a --port ${PORT}", "needs_mib": 10}}` + sections + `}`
	}
	type row struct {
		row, name, doc string
		left           []string // RetiredSettingsIn
		local          string
		unknown        []string
	}
	rows := []row{
		{row: "1 live form", name: "live form", doc: liveForm,
			left: []string{"fleet.stale_after", "fleet.url", "membership", "recovery"}, local: "host-1"},
		{row: "2 name moved", name: "no local_node", doc: doc(``, `"fleet": {"local_node": "host-1"}`), local: "host-1"},
		{row: "2 name moved", name: "blank local_node", doc: doc(`"local_node": "  "`, `"fleet": {"local_node": "host-1"}`), local: "host-1"},
		{row: "2 name moved", name: "null local_node", doc: doc(`"local_node": null`, `"fleet": {"local_node": "host-1"}`), local: "host-1"},
		{row: "2 name moved", name: "blank fleet name", doc: doc(``, `"fleet": {"local_node": " "}`)},
		{row: "3 both set", name: "the same", doc: doc(`"local_node": "host-1"`, `"fleet": {"local_node": "host-1"}`), local: "host-1"},
		{row: "3 both set", name: "different", doc: doc(`"local_node": "host-2"`, `"fleet": {"local_node": "host-1"}`),
			left: []string{"fleet.local_node"}, local: "host-2"},
		{row: "4 membership", name: "agents", doc: doc(`"membership": "agents"`, ""), left: []string{"membership"}},
		{row: "4 membership", name: "fleet", doc: doc(`"membership": "fleet"`, ""), left: []string{"membership"}},
		{row: "4 membership", name: "neither", doc: doc(`"membership": 7`, ""), left: []string{"membership"}},
		{row: "5 recovery", name: "on", doc: doc(``, `"recovery": {"enabled": true, "actions": ["reboot"]}`), left: []string{"recovery"}},
		{row: "5 recovery", name: "values once refused", doc: doc(``, `"recovery": {"enabled": "yes", "actions": ["format_disk"], "min_interval": 1, "x": {}}`),
			left: []string{"recovery"}},
		{row: "6 node_overrides", name: "entries", doc: doc(``, `"node_overrides": {"a": {"rpc": "192.0.2.1:50052", "weight": 2}}`), left: []string{"node_overrides"}},
		{row: "6 node_overrides", name: "a bad entry", doc: doc(``, `"node_overrides": {"a": {"rpc": "nowhere"}, "b": 3}`), left: []string{"node_overrides"}},
		{row: "7 wrong type", name: "fleet name not a string", doc: doc(``, `"fleet": {"local_node": 5}`), left: []string{"fleet.local_node"}},
		{row: "7 wrong type", name: "fleet keys once refused", doc: doc(``, `"fleet": {"stale_after": -1, "from_the_future": []}`),
			left: []string{"fleet.from_the_future", "fleet.stale_after"}},
		{row: "8 empty", name: "all empty", doc: doc(``, `"fleet": {}, "recovery": {}, "node_overrides": {}`)},
		{row: "8 empty", name: "all null", doc: doc(``, `"fleet": null, "recovery": null, "node_overrides": null`)},
		{row: "8 empty", name: "none", doc: doc(``, "")},
		{row: "9 other unknown fields", name: "beside old sections", doc: doc(`"x_setting": 1`, `"fleet": {"url": ""}, "x_section": {}`),
			left: []string{"fleet.url"}, unknown: []string{"settings.x_setting", "x_section"}},
	}
	rows = append(rows,
		row{row: "10 name case", name: "other case, empty", doc: doc(``, `"Fleet": {}, "RECOVERY": {}, "Node_Overrides": {}`)},
		row{row: "10 name case", name: "other case, filled", doc: doc(``, `"Fleet": {"local_node": "host-1"}, "Recovery": {"enabled": true}`),
			left: []string{"recovery"}, local: "host-1"},
		row{row: "11 twice", name: "same key", doc: doc(``, `"fleet": {"local_node": "host-1"}, "fleet": {"url": "u"}`),
			left: []string{"fleet.url"}, local: "host-1"},
		row{row: "11 twice", name: "by case", doc: doc(``, `"fleet": {"local_node": "host-1"}, "Fleet": {"url": "u"}`),
			left: []string{"fleet.url"}, local: "host-1"},
		row{row: "11 twice", name: "then null", doc: doc(``, `"fleet": {"local_node": "host-1"}, "fleet": null`), local: "host-1"},
		row{row: "11 twice", name: "null first", doc: doc(``, `"fleet": null, "fleet": {"local_node": "host-1"}`), local: "host-1"},
		// a number no float holds: the section cannot be decoded, and is named
		row{row: "12 undecodable", name: "recovery", doc: doc(``, `"recovery": 1e999`), left: []string{"recovery"}},
		row{row: "12 undecodable", name: "node_overrides", doc: doc(``, `"node_overrides": {"a": 1e999}`), left: []string{"node_overrides"}},
		row{row: "12 undecodable", name: "fleet", doc: doc(``, `"fleet": 1e999`), left: []string{"fleet"}},
	)
	// an old section of any other type than its own
	for _, section := range []string{"fleet", "recovery", "node_overrides"} {
		for _, v := range []string{`5`, `"x"`, `true`, `[]`, `[{"a": 1}]`, `0`, `""`, `false`} {
			rows = append(rows, row{row: "7 wrong type", name: section + " = " + v, doc: doc(``, fmt.Sprintf("%q: %s", section, v)), left: []string{section}})
		}
	}
	for _, r := range rows {
		t.Run(r.row+"/"+r.name, func(t *testing.T) {
			d, unknown, err := ParseStoredDocument([]byte(r.doc))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !slices.Equal(unknown, r.unknown) {
				t.Errorf("unknown %q, want %q", unknown, r.unknown)
			}
			if got := RetiredSettingsIn([]byte(r.doc)); !slices.Equal(got, r.left) {
				t.Errorf("named %q, want %q", got, r.left)
			}
			c, err := Build(d, Bootstrap{}, Options{})
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if c.LocalNodeName() != r.local || len(c.Profiles) != 1 {
				t.Errorf("local node %q (want %q), profiles %d", c.LocalNodeName(), r.local, len(c.Profiles))
			}
			// what is written next holds none of it, keeps the name and reads silently
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			for _, old := range []string{`"fleet"`, `"recovery"`, `"node_overrides"`, `"membership"`} {
				if strings.Contains(string(b), old) {
					t.Errorf("stored again with %s: %s", old, b)
				}
			}
			d2, unknown2, err := ParseStoredDocument(b)
			if err != nil || len(unknown2) != 0 || len(RetiredSettingsIn(b)) != 0 {
				t.Fatalf("read again: %v, unknown %q, named %q", err, unknown2, RetiredSettingsIn(b))
			}
			if c2, err := Build(d2, Bootstrap{}, Options{}); err != nil || c2.LocalNodeName() != r.local {
				t.Fatalf("built again: %v", err)
			}
		})
	}
}

// An import of a file with old sections is accepted: each left-out part is
// named in a note and fleet.local_node is moved. Any other unknown field is
// still refused, and a client's write of membership is told it is retired.
func TestImportWithOldSections(t *testing.T) {
	want := []string{
		"settings: membership is not used any more and was left out",
		"recovery is not used any more and was left out",
		"fleet.stale_after is not used any more and was left out",
		"fleet.url is not used any more and was left out",
	}
	d, notes, err := ParseDocument([]byte(liveForm))
	if err != nil || !slices.Equal(notes, want) || d.Settings["local_node"] != "host-1" || d.Settings["membership"] != nil {
		t.Fatalf("JSON: %v, notes %q, document %+v", err, notes, d)
	}
	for in, notes := range map[string][]string{
		`{"fleet": 5, "recovery": [], "node_overrides": "x"}`: {"recovery is not used any more and was left out",
			"node_overrides is not used any more and was left out", "fleet is not used any more and was left out"},
		`{"fleet": {}, "recovery": null, "node_overrides": {}}`: nil,
		`{"settings": null, "fleet": {"local_node": "host-1"}}`: nil,
		`null`: nil,
	} {
		if _, got, err := ParseDocument([]byte(in)); err != nil || !slices.Equal(got, notes) {
			t.Errorf("%s: %v, notes %q, want %q", in, err, got, notes)
		}
	}
	for _, in := range []string{`{"fleet": {}, "x_section": {}}`, `{"fleets": {}}`, `{"Document": {}}`, `{"oldSections": {}}`,
		`{"recovery": {}, "tiers": [{"match": {"local": true}, "priority": 1, "glow": true}]}`} {
		if _, _, err := ParseDocument([]byte(in)); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: %v, want an unknown field", in, err)
		}
	}

	imp, err := ParseYAMLImport([]byte(`
defaults: {membership: fleet}
fleet: {url: "http://192.0.2.1:8090", local_node: host-1, stale_after: 30s}
recovery: {enabled: true, actions: [reboot]}
node_overrides: {a: {rpc: "192.0.2.1:50052"}}
profiles: {}
`), Bootstrap{}, Options{})
	wantYAML := []string{
		"recovery is not used any more and was left out",
		"node_overrides is not used any more and was left out",
		"fleet.stale_after is not used any more and was left out",
		"fleet.url is not used any more and was left out",
		"defaults: membership is not used any more and was left out",
	}
	if err != nil || !slices.Equal(imp.Notes, wantYAML) || imp.Doc.Settings["local_node"] != "host-1" || imp.Config.LocalNodeName() != "host-1" {
		t.Fatalf("YAML: %v, %+v", err, imp)
	}
	for yml, local := range map[string]string{
		"local_node: host-2\nfleet: {local_node: host-1}\nprofiles: {}\n": "host-2",
		"fleet: 5\nrecovery: []\nnode_overrides: x\nprofiles: {}\n":       "",
		"fleet:\nrecovery: {}\nprofiles: {}\n":                            "",
		"fleet: {1: 2}\nprofiles: {}\n":                                   "",
	} {
		imp, err := ParseYAMLImport([]byte(yml), Bootstrap{}, Options{})
		if err != nil || imp.Config.LocalNodeName() != local {
			t.Errorf("%q: %v", yml, err)
		}
	}
	if _, err := Parse([]byte("fleets: {}\nprofiles: {}\n")); err == nil {
		t.Error("an unknown key of a file is accepted")
	}

	if err := RetiredSettingError(ScopeSettings, "membership"); err == nil || !strings.Contains(err.Error(), "is retired") {
		t.Errorf("a write of membership: %v", err)
	}
	if _, err := CoerceSetting(ScopeSettings, "membership", "agents"); err == nil || !strings.Contains(err.Error(), "is retired") {
		t.Errorf("a write of membership: %v", err)
	}
}
