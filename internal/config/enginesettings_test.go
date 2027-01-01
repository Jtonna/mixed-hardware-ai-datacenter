package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// engine_settings is stored in the document, built into Config with every
// whole number an int64, and survives the JSON round trip of a stored
// revision, the tolerant parse of a stored document and a YAML import.
func TestEngineSettingsRoundTrip(t *testing.T) {
	doc, _, err := ParseDocument([]byte(`{"engine_settings": {"llama": {"cache_ram_mib": 2048, "host_no_mmap": true, "local_device": "Vulkan0", "fill_reserve": 0.25}, "images": {}}}`))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Build(doc, Bootstrap{ModelsDir: "/m"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		"llama":  {"cache_ram_mib": int64(2048), "host_no_mmap": true, "local_device": "Vulkan0", "fill_reserve": 0.25},
		"images": {},
	}
	if !reflect.DeepEqual(c.EngineSettings, want) {
		t.Fatalf("built %#v, want %#v", c.EngineSettings, want)
	}
	if got := c.EngineSettingsFor("llama"); !reflect.DeepEqual(got, want["llama"]) {
		t.Fatalf("EngineSettingsFor %#v", got)
	}
	if c.EngineSettingsFor("none") != nil {
		t.Fatal("an engine with no settings has some")
	}
	got := c.EngineSettingsFor("llama")
	got["cache_ram_mib"] = int64(1)
	if c.EngineSettings["llama"]["cache_ram_mib"] != int64(2048) {
		t.Fatal("EngineSettingsFor shares the configuration's map")
	}

	b, _ := json.Marshal(doc)
	stored, unknown, err := ParseStoredDocument(b)
	if err != nil || len(unknown) != 0 {
		t.Fatalf("stored parse: unknown %v, %v", unknown, err)
	}
	again, err := stored.Clone()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := Build(again, Bootstrap{ModelsDir: "/m"}, Options{})
	if err != nil || !reflect.DeepEqual(c2.EngineSettings, want) {
		t.Fatalf("after the round trip %#v, %v", c2.EngineSettings, err)
	}

	// a document stored before the section existed has none
	old, _, err := ParseDocument([]byte(`{"settings": {}}`))
	if err != nil || old.EngineSettings == nil || len(old.EngineSettings) != 0 {
		t.Fatalf("old document: %#v %v", old.EngineSettings, err)
	}

	imp, err := ParseYAMLImport([]byte("engine_settings:\n  llama:\n    cache_ram_mib: 2048\n    host_no_mmap: true\n    local_device: Vulkan0\n    fill_reserve: 0.25\n  images: {}\nprofiles: {}\n"),
		Bootstrap{ModelsDir: "/m"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(imp.Config.EngineSettings, want) {
		t.Fatalf("import built %#v", imp.Config.EngineSettings)
	}
	if imp.Doc.EngineSettings["llama"]["local_device"] != "Vulkan0" {
		t.Fatalf("import document %#v", imp.Doc.EngineSettings)
	}
}

// A document without engine settings is written (stored, cloned, exported)
// byte for byte as before the section existed, so an older image reads it
// with no unknown field; a document that has them writes the section
// (pre-review finding 3). preR3Document is Document as it was at dad38bb.
func TestEngineSettingsUnusedNotWritten(t *testing.T) {
	type preR3Document struct {
		Settings      map[string]any              `json:"settings"`
		Tiers         []TierSpec                  `json:"tiers"`
		Profiles      map[string]*ProfileSpec     `json:"profiles"`
		ExcludeNodes  []string                    `json:"exclude_nodes"`
		NoAutoNodes   []string                    `json:"no_auto_nodes"`
		NodeOverrides map[string]NodeOverrideSpec `json:"node_overrides"`
		Recovery      map[string]any              `json:"recovery"`
		Fleet         map[string]any              `json:"fleet"`
	}
	empty, _ := json.Marshal(NewDocument())
	if want := `{"settings":{},"tiers":[],"profiles":{},"exclude_nodes":[],"no_auto_nodes":[],"node_overrides":{},"recovery":{},"fleet":{}}`; string(empty) != want {
		t.Fatalf("empty document\n got %s\nwant %s", empty, want)
	}
	doc, _, err := ParseDocument([]byte(`{"settings": {"min_share_mib": 3}, "tiers": [{"match": {"hostname": "pod-*"}, "priority": 1, "link_mb_s": 11}],
		"profiles": {"m": {"model": "m.gguf", "ctx": 4096}}, "exclude_nodes": ["x"], "fleet": {}, "engine_settings": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	again, err := doc.Clone()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []*Document{doc, again} {
		got, _ := json.Marshal(d)
		old, _ := json.Marshal(preR3Document{d.Settings, d.Tiers, d.Profiles, d.ExcludeNodes, d.NoAutoNodes, d.NodeOverrides, d.Recovery, d.Fleet})
		if string(got) != string(old) {
			t.Fatalf("a document without engine settings\n got %s\nwant %s", got, old)
		}
		if _, unknown, err := ParseStoredDocument(got); err != nil || len(unknown) != 0 || d.EngineSettings == nil {
			t.Fatalf("stored parse: unknown %v, %v; in memory %#v", unknown, err, d.EngineSettings)
		}
	}
	doc.EngineSettings["llama"] = map[string]any{"ctx_checkpoints": 8}
	if got, _ := json.Marshal(doc); !strings.Contains(string(got), `"engine_settings":{"llama":{"ctx_checkpoints":8}}`) {
		t.Fatalf("a document with engine settings does not write them: %s", got)
	}
}

// Validation is of the shape only: engine names, key spelling, scalar
// values. Any key is allowed (the core never interprets one).
func TestEngineSettingsValidation(t *testing.T) {
	build := func(js string) error {
		doc, _, err := ParseDocument([]byte(js))
		if err != nil {
			return err
		}
		_, err = Build(doc, Bootstrap{ModelsDir: "/m"}, Options{})
		return err
	}
	if err := build(`{"engine_settings": {"my-engine.v2": {"anything_at_all": "x", "n2": -3, "f": 1e300}}}`); err != nil {
		t.Fatalf("a valid section refused: %v", err)
	}
	long := strings.Repeat("x", MaxEngineSettingBytes+1)
	many := map[string]any{}
	for i := 0; i <= MaxEngineSettingKeys; i++ {
		many["k"+strings.Repeat("a", i%5)+string(rune('a'+i%26))+string(rune('a'+i/26))] = 1
	}
	mb, _ := json.Marshal(map[string]any{"engine_settings": map[string]any{"e": many}})
	for _, tt := range []struct{ name, js, want string }{
		{"engine name", `{"engine_settings": {"Llama": {}}}`, `"Llama" is not an engine name`},
		{"key spelling", `{"engine_settings": {"llama": {"Cache": 1}}}`, `llama: "Cache" is not a key`},
		{"key leading digit", `{"engine_settings": {"llama": {"1x": 1}}}`, `"1x" is not a key`},
		{"list", `{"engine_settings": {"llama": {"k": [1, 2]}}}`, "llama: k: must be a string, a number or a boolean"},
		{"object", `{"engine_settings": {"llama": {"k": {"a": 1}}}}`, "llama: k: must be a string, a number or a boolean"},
		{"null", `{"engine_settings": {"llama": {"k": null}}}`, "llama: k: has no value (null)"},
		{"line break", `{"engine_settings": {"llama": {"k": "a\nb"}}}`, "llama: k: must be one line of text"},
		{"long string", `{"engine_settings": {"llama": {"k": "` + long + `"}}}`, "bytes; at most 1024"},
		{"too many keys", string(mb), "keys; at most 64"},
	} {
		err := build(tt.js)
		if err == nil || !strings.Contains(err.Error(), "engine_settings: ") || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error with %q", tt.name, err, tt.want)
		}
	}
	// the YAML file is checked the same way
	err := parseErr(baseHeader + "engine_settings:\n  llama:\n    k: [1]\n")
	if err == nil || !strings.Contains(err.Error(), "engine_settings: llama: k: must be") {
		t.Fatalf("YAML list value: %v", err)
	}
}
