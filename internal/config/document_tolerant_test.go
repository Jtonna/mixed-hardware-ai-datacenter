package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A stored document written by a newer version may carry fields this
// version does not know: a new optional profile field, a new setting, a
// field of a tier. ParseStoredDocument keeps everything it understands,
// drops the rest, and names each unknown field (map keys as *); ParseDocument
// (what clients send) still refuses them.
func TestParseStoredDocumentToleratesUnknownFields(t *testing.T) {
	doc := `{
	  "settings": {"queue_timeout": "90s", "x_setting_from_the_future": 7},
	  "tiers": [{"match": {"hostname": "pod-*", "rack": "r1"}, "priority": 1, "glow": true}],
	  "profiles": {
	    "qwen": {"kind": "command", "cmd": "a --port ${PORT}", "needs_mib": 4096, "x_field_from_the_future": "a small model", "ttl": "5m"},
	    "gemma": {"kind": "command", "cmd": "b --port ${PORT}", "needs_mib": 2048, "x_field_from_the_future": "another"}
	  },
	  "exclude_nodes": ["a"],
	  "node_overrides": {"a": {"rpc": "192.0.2.1:50052", "weight": 2}},
	  "recovery": {},
	  "fleet": {},
	  "x_top_from_the_future": {"x": 1}
	}`
	if _, _, err := ParseDocument([]byte(doc)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("a client document with unknown fields is accepted: %v", err)
	}
	d, unknown, err := ParseStoredDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"node_overrides.*.weight", "profiles.*.x_field_from_the_future", "settings.x_setting_from_the_future", "tiers[].glow", "tiers[].match.rack", "x_top_from_the_future"}
	if !reflect.DeepEqual(unknown, want) {
		t.Fatalf("unknown fields %q, want %q", unknown, want)
	}
	if len(d.Profiles) != 2 || d.Profiles["qwen"].Cmd != "a --port ${PORT}" || d.Profiles["qwen"].NeedsMiB != 4096 || d.Profiles["qwen"].TTL == nil {
		t.Fatalf("known profile fields lost: %+v", d.Profiles["qwen"])
	}
	if d.Settings["queue_timeout"] != "90s" || d.Settings["x_setting_from_the_future"] != nil {
		t.Fatalf("settings %v", d.Settings)
	}
	if d.Tiers[0].Match.Hostname != "pod-*" || d.Tiers[0].Priority != 1 || d.NodeOverrides["a"].RPC != "192.0.2.1:50052" {
		t.Fatalf("tiers or overrides lost: %+v %+v", d.Tiers, d.NodeOverrides)
	}
	// what is kept builds: the unknown setting no longer fails validation
	if _, err := Build(d, Bootstrap{}, Options{}); err != nil {
		t.Fatalf("the kept document does not build: %v", err)
	}
	// a document with no unknown field reports none, and round-trips
	b, _ := json.Marshal(d)
	d2, unknown2, err := ParseStoredDocument(b)
	if err != nil || len(unknown2) != 0 || !reflect.DeepEqual(d, d2) {
		t.Fatalf("round trip: %v %q", err, unknown2)
	}
	// broken JSON is still an error
	if _, _, err := ParseStoredDocument([]byte(`{"profiles": `)); err == nil {
		t.Fatal("broken JSON accepted")
	}
}

// A retired setting (ui_model_actions, v47 and v48) in a stored document is
// dropped quietly: not an unknown field, not served, the rest kept. In a
// YAML file it is read and ignored. What a client sends stays strict.
func TestRetiredSettingDropped(t *testing.T) {
	d, unknown, err := ParseStoredDocument([]byte(`{"settings":{"queue_timeout":"90s","ui_model_actions":false}}`))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("%v %v", unknown, err)
	}
	if _, ok := d.Settings["ui_model_actions"]; ok || d.Settings["queue_timeout"] != "90s" {
		t.Fatalf("settings %v", d.Settings)
	}
	if _, ok := findField(ScopeSettings, "ui_model_actions"); ok {
		t.Fatal("still in the schema")
	}
	if _, err := Parse([]byte("ui_model_actions: false\nprofiles: {}\n")); err != nil {
		t.Fatalf("a file with it: %v", err)
	}
}

// server_bin, retired with the check of the scheduler's own engine build: a
// stored document, an export and a YAML file that have it are taken without
// it, and RetiredSettingsIn names it for the warning at start.
func TestServerBinIsRetired(t *testing.T) {
	doc := []byte(`{"settings":{"queue_timeout":"90s","server_bin":"/opt/x --flag"},"profiles":{}}`)
	d, unknown, err := ParseStoredDocument(doc)
	if err != nil || len(unknown) != 0 || len(d.Settings) != 1 {
		t.Fatalf("stored: %v %v %v", d, unknown, err)
	}
	if got := RetiredSettingsIn(doc); len(got) != 1 || got[0] != "server_bin" {
		t.Fatalf("retired %v", got)
	}
	for _, b := range []string{`{"settings":{"queue_timeout":"90s"}}`, `{"settings":{"from_the_future":1}}`, `{}`, `{`} {
		if got := RetiredSettingsIn([]byte(b)); got != nil {
			t.Errorf("%s: retired %v", b, got)
		}
	}
	d, notes, err := ParseDocument(doc)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "server_bin") || len(d.Settings) != 1 {
		t.Fatalf("export: %v %q %v", d, notes, err)
	}
	imp, err := ParseYAMLImport([]byte("defaults: {queue_timeout: 90s, server_bin: \"\"}\nprofiles: {}\n"), Bootstrap{}, Options{})
	if err != nil || len(imp.Notes) != 1 || !strings.Contains(imp.Notes[0], "server_bin") {
		t.Fatalf("file: %+v %v", imp, err)
	}
}

// requests_live_timings is retired the same way.
func TestRequestsLiveTimingsIsRetired(t *testing.T) {
	doc := []byte(`{"settings":{"queue_timeout":"90s","requests_live_timings":true},"profiles":{}}`)
	d, unknown, err := ParseStoredDocument(doc)
	if err != nil || len(unknown) != 0 || len(d.Settings) != 1 {
		t.Fatalf("stored: %v %v %v", d, unknown, err)
	}
	if got := RetiredSettingsIn(doc); len(got) != 1 || got[0] != "requests_live_timings" {
		t.Fatalf("retired %v", got)
	}
	d, notes, err := ParseDocument(doc)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "requests_live_timings") || len(d.Settings) != 1 {
		t.Fatalf("export: %v %q %v", d, notes, err)
	}
	imp, err := ParseYAMLImport([]byte("defaults: {queue_timeout: 90s}\nrequests_live_timings: true\nprofiles: {}\n"), Bootstrap{}, Options{})
	if err != nil || !slices.Equal(imp.Notes, []string{"settings: requests_live_timings is not used any more and was left out"}) {
		t.Fatalf("file: %+v %v", imp, err)
	}
}

// max_pool and worker_model_dir are retired the same way.
func TestMaxPoolAndWorkerModelDirAreRetired(t *testing.T) {
	for _, tc := range []struct{ key, value string }{{"max_pool", "0"}, {"worker_model_dir", "true"}} {
		// stored: dropped, not unknown, named once for the warning at start
		doc := []byte(`{"settings":{"queue_timeout":"90s","` + tc.key + `":` + tc.value + `},"profiles":{}}`)
		d, unknown, err := ParseStoredDocument(doc)
		if err != nil || len(unknown) != 0 || len(d.Settings) != 1 {
			t.Fatalf("%s stored: %v %v %v", tc.key, d, unknown, err)
		}
		if got := RetiredSettingsIn(doc); !slices.Equal(got, []string{tc.key}) {
			t.Fatalf("%s retired %v", tc.key, got)
		}
		if _, err := Build(d, Bootstrap{ModelsDir: "/m"}, Options{}); err != nil {
			t.Fatalf("%s: the stored document does not build: %v", tc.key, err)
		}
		if _, err := Parse([]byte("defaults: {" + tc.key + ": " + tc.value + "}\nprofiles: {}\n")); err != nil {
			t.Fatalf("%s: a file with it: %v", tc.key, err)
		}
		// import: left out with one note
		want := []string{"settings: " + tc.key + " is not used any more and was left out"}
		d, notes, err := ParseDocument(doc)
		if err != nil || !slices.Equal(notes, want) || len(d.Settings) != 1 {
			t.Fatalf("%s export: %v %q %v", tc.key, d, notes, err)
		}
		imp, err := ParseYAMLImport([]byte("defaults: {queue_timeout: 90s, "+tc.key+": "+tc.value+"}\nprofiles: {}\n"), Bootstrap{}, Options{})
		if err != nil || !slices.Equal(imp.Notes, []string{"defaults: " + tc.key + " is not used any more and was left out"}) {
			t.Fatalf("%s file: %+v %v", tc.key, imp, err)
		}
		// write: refused as retired
		if err := RetiredSettingError(ScopeSettings, tc.key); err == nil {
			t.Fatalf("%s: a write is not refused", tc.key)
		}
	}
}
