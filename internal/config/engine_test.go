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
	return Build(d, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }})
}

// engine is optional; when written it must name a registered engine, the
// one the profile's kind runs with. kind keeps working without it.
func TestProfileEngineField(t *testing.T) {
	ctx := 4096
	llama := func(e string) *ProfileSpec { return &ProfileSpec{Model: "m.gguf", Ctx: &ctx, Engine: e} }
	checkEngineField(t, []engineFieldCase{
		{"llama, none", llama(""), ""},
		{"llama, llama", llama("llama"), ""},
		{"unknown", llama("vllm"), `engine: unknown engine "vllm" (want generic or llama)`},
		{"llama kind, generic engine", llama("generic"), `engine: "generic" does not run kind: llama profiles (kind llama runs with engine llama)`},
	})
}

func TestProfileEngineField_Command(t *testing.T) {
	command := func(e string) *ProfileSpec {
		return &ProfileSpec{Kind: "command", Cmd: "srv --port ${PORT}", NeedsMiB: 100, Engine: e}
	}
	checkEngineField(t, []engineFieldCase{
		{"command, none", command(""), ""},
		{"command, generic", command("generic"), ""},
		{"unknown on command", command("vllm"), `engine: unknown engine "vllm"`},
		{"command kind, llama engine", command("llama"), `engine: "llama" does not run kind: command profiles`},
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

// build, files and options are refused until an engine reads them, so no
// stored profile carries a field an older release does not know; a
// profile without them builds and writes none of them back.
func TestProfileUnreadEngineFieldsRefused(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"build", `{"repo":"r","ref":"v1"}`},
		{"files", `["a.gguf"]`},
		{"options", `{"threads":8}`},
		{"build", `""`},
	} {
		in := `{"profiles":{"p":{"kind":"command","cmd":"srv --port ${PORT}","needs_mib":100,"` + tc.field + `":` + tc.value + `}}}`
		want := `profile "p": ` + tc.field + `: not supported yet (no engine reads it in this release)`
		d, err := ParseDocument([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Build(d, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s %s: err %v, want %q", tc.field, tc.value, err, want)
		}
		sd, _, err := ParseStoredDocument([]byte(in))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Build(sd, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("stored %s %s: err %v, want %q", tc.field, tc.value, err, want)
		}
	}
	pd, err := ParseDocument([]byte(`{"profiles":{"p":{"kind":"command","cmd":"srv --port ${PORT}","needs_mib":100,"engine":"generic"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(pd, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }}); err != nil {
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

func TestEngineInProfileSchema(t *testing.T) {
	for _, f := range profileFields {
		if f.Key == "engine" {
			if f.Type != "enum" || !f.Nullable || strings.Join(f.Enum, ",") != "llama,generic" {
				t.Fatalf("%+v", f)
			}
			return
		}
	}
	t.Fatal("engine is not in the profile schema")
}
