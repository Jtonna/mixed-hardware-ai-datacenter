package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// The profile document (API, stored config) carries max_nodes as written,
// and the schema lists it.
func TestMaxNodesInSpecAndSchema(t *testing.T) {
	two := 2
	b, err := json.Marshal(ProfileSpec{Model: "m.gguf", MaxNodes: &two})
	if err != nil || !strings.Contains(string(b), `"max_nodes":2`) {
		t.Fatalf("spec json %s (%v), want max_nodes 2", b, err)
	}
	b, _ = json.Marshal(ProfileSpec{Model: "m.gguf"})
	if strings.Contains(string(b), "max_nodes") {
		t.Fatalf("unset max_nodes written: %s", b)
	}
	// the API body (JSON) refuses a fraction or a string
	for _, bad := range []string{`{"max_nodes":1.5}`, `{"max_nodes":"2"}`} {
		var sp ProfileSpec
		if err := json.Unmarshal([]byte(bad), &sp); err == nil {
			t.Fatalf("%s decoded to %v, want an error", bad, *sp.MaxNodes)
		}
	}
	found := false
	for _, f := range profileFields {
		if f.Key == "max_nodes" {
			found = true
			if f.Type != "int" || f.Min == nil || *f.Min != 1 || f.AppliesTo != "llama" || !strings.Contains(f.Description, "host") {
				t.Fatalf("schema field %+v", f)
			}
		}
	}
	if !found {
		t.Fatal("max_nodes missing from the profile schema")
	}
}
