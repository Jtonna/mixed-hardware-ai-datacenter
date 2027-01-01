package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func buildOne(t *testing.T, spec *ProfileSpec) (*Config, error) {
	t.Helper()
	d := NewDocument()
	d.Profiles["p"] = spec
	return Build(d, Bootstrap{ModelsDir: "/models"}, Options{})
}

// engine is optional; when written it must name the engine the profile's
// kind runs with. kind keeps working without it.
func TestProfileEngineField(t *testing.T) {
	command := func(e string) *ProfileSpec {
		return &ProfileSpec{Kind: "command", Cmd: "srv --port ${PORT}", NeedsMiB: 100, Engine: e}
	}
	checkEngineField(t, []engineFieldCase{
		{"command, none", command(""), ""},
		{"command, generic", command("generic"), ""},
		{"unknown on command", command("vllm"), `engine: unknown engine "vllm"`},
		{"command kind, llama engine", command("llama"), `engine: unknown engine "llama"`},
	})
}

type engineFieldCase struct {
	name string
	spec *ProfileSpec
	err  string
}

func checkEngineField(t *testing.T, cases []engineFieldCase) {
	t.Helper()
	for _, tc := range cases {
		c, err := buildOne(t, tc.spec)
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.err)
		case tc.err == "" && c.Profiles["p"].Engine != tc.spec.Engine:
			t.Errorf("%s: core engine %q, want the field as written %q", tc.name, c.Profiles["p"].Engine, tc.spec.Engine)
		}
	}
}

// options on a command profile are refused until an engine reads them; a
// profile without them builds and writes none of them back.
func TestProfileUnreadEngineFieldsRefused(t *testing.T) {
	in := `{"profiles":{"p":{"kind":"command","cmd":"srv --port ${PORT}","needs_mib":100,"options":{"threads":8}}}}`
	want := `profile "p": options: not supported yet (no engine reads it in this release)`
	d, _, err := ParseDocument([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(d, Bootstrap{ModelsDir: "/models"}, Options{}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err %v, want %q", err, want)
	}
	sd, _, err := ParseStoredDocument([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(sd, Bootstrap{ModelsDir: "/models"}, Options{}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stored: err %v, want %q", err, want)
	}
	pd, _, err := ParseDocument([]byte(`{"profiles":{"p":{"kind":"command","cmd":"srv --port ${PORT}","needs_mib":100,"engine":"generic"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(pd, Bootstrap{ModelsDir: "/models"}, Options{}); err != nil {
		t.Fatal(err)
	}
	pd.Profiles["p"].Engine = ""
	out, _ := json.Marshal(pd.Profiles["p"])
	for _, k := range []string{"engine", "build", "files", "options"} {
		if strings.Contains(string(out), `"`+k+`"`) {
			t.Errorf("%s written for a profile without it: %s", k, out)
		}
	}
}

// build and files are retired profile fields: a stored one is dropped, an
// import leaves it out with a note.
func TestProfileBuildAndFilesAreRetired(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"build", `{"repo":"r","ref":"v1"}`},
		{"files", `["a.gguf"]`},
		{"build", `""`},
	} {
		in := []byte(`{"profiles":{"p":{"kind":"command","cmd":"srv --port ${PORT}","needs_mib":100,"` + tc.field + `":` + tc.value + `}}}`)
		sd, unknown, err := ParseStoredDocument(in)
		if err != nil || len(unknown) != 0 {
			t.Fatalf("stored %s: %v %v", tc.field, unknown, err)
		}
		d, notes, err := ParseDocument(in)
		if err != nil || len(notes) != 1 || notes[0] != `profile "p": `+tc.field+` is not used any more and was left out` {
			t.Fatalf("import %s: %q %v", tc.field, notes, err)
		}
		for _, doc := range []*Document{sd, d} {
			if _, err := Build(doc, Bootstrap{ModelsDir: "/models"}, Options{}); err != nil {
				t.Errorf("%s: %v", tc.field, err)
			}
			if out, _ := json.Marshal(doc.Profiles["p"]); strings.Contains(string(out), `"`+tc.field+`"`) {
				t.Errorf("%s written back: %s", tc.field, out)
			}
		}
		imp, err := ParseYAMLImport([]byte("profiles:\n  p:\n    kind: command\n    cmd: srv --port ${PORT}\n    needs_mib: 100\n    "+tc.field+": "+tc.value+"\n"), Bootstrap{}, Options{})
		if err != nil || len(imp.Notes) != 1 || !strings.Contains(imp.Notes[0], tc.field) {
			t.Fatalf("file %s: %+v %v", tc.field, imp, err)
		}
	}
}

func TestEngineInProfileSchema(t *testing.T) {
	for _, f := range profileFields {
		if f.Key == "engine" {
			if f.Type != "enum" || !f.Nullable || strings.Join(f.Enum, ",") != "generic" {
				t.Fatalf("%+v", f)
			}
			return
		}
	}
	t.Fatal("engine is not in the profile schema")
}
