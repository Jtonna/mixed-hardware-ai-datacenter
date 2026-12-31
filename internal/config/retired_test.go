package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const retiredDoc = `{"settings": {"ttl": "10m0s", "cache_ram_mib": 512, "forced_fit_check": "warn"},
	"profiles": {"c": {"kind": "command", "cmd": "run ${PORT}", "needs_mib": 5, "load_stall_timeout": "9s", "ctx_above_trained": true}}}`

// The settings and profile fields only the built-in profiles used: a stored
// document that still has them is read without them, whether an unknown key
// would be refused or not.
func TestRetiredKeysOfAStoredDocumentAreDropped(t *testing.T) {
	d, unknown, err := ParseStoredDocument([]byte(retiredDoc))
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Errorf("unknown %v", unknown)
	}
	c, err := Build(d, Bootstrap{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Defaults.TTL.Minutes() != 10 || c.Profiles["c"].NeedsMiB != 5 {
		t.Errorf("%+v", c.Profiles["c"])
	}
	b, _ := json.Marshal(d)
	for _, k := range []string{"cache_ram_mib", "forced_fit_check", "load_stall_timeout", "ctx_above_trained"} {
		if strings.Contains(string(b), k) {
			t.Errorf("%s is written again: %s", k, b)
		}
	}
}

// An export or a YAML file of an older version can be imported: the retired
// keys are left out and named. Any other unknown key is still an error.
func TestImportNamesRetiredKeys(t *testing.T) {
	want := []string{
		`settings: cache_ram_mib is not used any more and was left out`,
		`settings: forced_fit_check is not used any more and was left out`,
		`profile "c": load_stall_timeout is not used any more and was left out`,
		`profile "c": ctx_above_trained is not used any more and was left out`,
	}
	d, notes, err := ParseDocument([]byte(retiredDoc))
	if err != nil || !sameSet(notes, want) || len(d.Settings) != 1 {
		t.Fatalf("notes %q, settings %v, err %v", notes, d, err)
	}
	if _, _, err := ParseDocument([]byte(strings.Replace(retiredDoc, "ctx_above_trained", "ctx_above", 1))); err == nil || !strings.Contains(err.Error(), "ctx_above") {
		t.Errorf("unknown profile field: %v", err)
	}

	yml := "defaults: {ttl: 10m, cache_ram_mib: 512, forced_fit_check: warn}\nprofiles:\n  c: {kind: command, cmd: \"run ${PORT}\", needs_mib: 5, load_stall_timeout: 9s, ctx_above_trained: true}\n"
	imp, err := ParseYAMLImport([]byte(yml), Bootstrap{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		want[i] = strings.Replace(want[i], "settings:", "defaults:", 1)
	}
	if !sameSet(imp.Notes, want) || imp.Doc.Settings["ttl"] != "10m0s" || len(imp.Doc.Settings) != 1 {
		t.Fatalf("notes %q, settings %v", imp.Notes, imp.Doc.Settings)
	}
	for _, bad := range []string{"defaults: {cache_ram: 5}\nprofiles: {}\n", "profiles:\n  c: {kind: command, cmd: \"run ${PORT}\", needs_mib: 5, ctx_above: 1}\n"} {
		if _, err := ParseYAMLImport([]byte(bad), Bootstrap{}, Options{}); err == nil || !strings.Contains(err.Error(), "not found in type") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}
