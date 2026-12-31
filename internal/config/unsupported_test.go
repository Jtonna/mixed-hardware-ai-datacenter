package config

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

const helloScript = "def plan(req, fleet):\n    return None\n"

func TestSupportedKinds(t *testing.T) {
	for kind, want := range map[string]bool{"script": true, "command": true, "": false, "llama": false, "weird": false} {
		if Supported(kind) != want {
			t.Errorf("%q: supported %v", kind, !want)
		}
	}
}

// A profile of another kind, or of none, is no part of Profiles. Its own
// settings are not checked, only that its names are its own; and it is
// refused unless the write may keep it.
func TestUnsupportedProfilesGoInTheirOwnTable(t *testing.T) {
	doc := NewDocument()
	doc.Profiles["old"] = storedSpec(t, `{"model":"../gone.gguf","ctx":-5,"aliases":["old-name"]}`)
	doc.Profiles["old-named"] = storedSpec(t, `{"kind":"llama","model":"gone.gguf"}`)
	doc.Profiles["s"] = &ProfileSpec{Kind: "script", Script: helloScript, Aliases: []string{"s-name"}}
	keep := Options{KeepUnsupported: KeepAllUnsupported}

	c, err := Build(doc, Bootstrap{}, keep)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Profiles) != 1 || c.Profiles["s"] == nil || len(c.Unsupported) != 2 {
		t.Fatalf("profiles %v, unsupported %v", c.Profiles, c.Unsupported)
	}
	for _, name := range []string{"old", "old-name", "old-named"} {
		if _, _, ok := c.Resolve(name); ok {
			t.Errorf("%s resolves", name)
		}
		if _, ok := c.ResolveUnsupported(name); !ok {
			t.Errorf("%s is not among the unsupported", name)
		}
	}
	want := `profile "old": kind: built-in llama profiles were removed; this version runs kind script and command. It is kept as stored: export or delete it.`
	if got := c.NotFoundText("old-name"); got != want {
		t.Errorf("text %q", got)
	}
	if got := c.NotFoundText("nobody"); got != `model "nobody" not found` {
		t.Errorf("text %q", got)
	}

	// a new write names each one refused, and every other problem too
	doc.Profiles["s"].Script = ""
	_, err = Build(doc, Bootstrap{}, Options{})
	if err == nil {
		t.Fatal("accepted")
	}
	for _, w := range []string{want, UnsupportedText("old-named", core.KindLlama), `profile "s": script: is required`} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	doc.Profiles["s"].Script = helloScript

	// names stay unique over both tables
	for alias, owner := range map[string]string{"old": "already a profile name", "old-name": "already used as an alias"} {
		doc.Profiles["s"].Aliases = []string{alias}
		if _, err := Build(doc, Bootstrap{}, keep); err == nil || !strings.Contains(err.Error(), owner) {
			t.Errorf("alias %s: %v", alias, err)
		}
	}
}

func TestUnsupportedKindOfAnotherVersion(t *testing.T) {
	if got := UnsupportedText("x", "weird"); strings.Contains(got, "llama") || !strings.Contains(got, `unknown kind "weird"`) {
		t.Fatalf("text %q", got)
	}
}

// storedSpec is a profile as a stored document has it.
func storedSpec(t *testing.T, text string) *ProfileSpec {
	t.Helper()
	p := &ProfileSpec{}
	if err := json.Unmarshal([]byte(text), p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A bad field before kind does not hide the kind: the refusal is about the
// field.
func TestABadFieldBeforeTheKind(t *testing.T) {
	var p ProfileSpec
	err := json.Unmarshal([]byte(`{"ttl":"abc","kind":"command","cmd":"x ${PORT}"}`), &p)
	if err == nil || p.Kept() || !strings.Contains(err.Error(), "duration") {
		t.Fatalf("kept %v, error %v", p.Kept(), err)
	}
}
