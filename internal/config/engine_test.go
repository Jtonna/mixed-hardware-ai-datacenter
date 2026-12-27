package config

import (
	"encoding/json"
	"reflect"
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
	command := func(e string) *ProfileSpec {
		return &ProfileSpec{Kind: "command", Cmd: "srv --port ${PORT}", NeedsMiB: 100, Engine: e}
	}
	for _, tc := range []struct {
		name string
		spec *ProfileSpec
		err  string
	}{
		{"llama, none", llama(""), ""},
		{"llama, llama", llama("llama"), ""},
		{"command, none", command(""), ""},
		{"command, generic", command("generic"), ""},
		{"unknown", llama("vllm"), `engine: unknown engine "vllm" (want generic or llama)`},
		{"unknown on command", command("vllm"), `engine: unknown engine "vllm"`},
		{"llama kind, generic engine", llama("generic"), `engine: "generic" does not run kind: llama profiles (kind llama runs with engine llama)`},
		{"command kind, llama engine", command("llama"), `engine: "llama" does not run kind: command profiles`},
	} {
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

// build, files and options are kept as written through the strict and the
// stored document readers and a clone, and change nothing else.
func TestProfileEngineSeamFieldsStoredNotRead(t *testing.T) {
	in := `{"profiles":{"p":{"model":"m.gguf","ctx":4096,"engine":"llama",` +
		`"build":{"repo":"r","ref":"v1"},"files":["a.gguf",{"path":"b"}],"options":{"threads":8,"x":[1,"y"]}}}}`
	d, err := ParseDocument([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	sd, unknown, err := ParseStoredDocument([]byte(in))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("stored: %v %v", unknown, err)
	}
	for _, doc := range []*Document{d, sd, d.Clone()} {
		p := doc.Profiles["p"]
		b, _ := json.Marshal(map[string]any{"build": p.Build, "files": p.Files, "options": p.Options})
		var got, want map[string]any
		_ = json.Unmarshal(b, &got)
		_ = json.Unmarshal([]byte(`{"build":{"repo":"r","ref":"v1"},"files":["a.gguf",{"path":"b"}],"options":{"threads":8,"x":[1,"y"]}}`), &want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("kept %v, want %v", got, want)
		}
	}
	plain := `{"profiles":{"p":{"model":"m.gguf","ctx":4096}}}`
	pd, _ := ParseDocument([]byte(plain))
	a, err := Build(d, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(pd, Bootstrap{ModelsDir: "/models"}, Options{FileExists: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	pa, pb := *a.Profiles["p"], *b.Profiles["p"]
	if pa.Engine != "llama" {
		t.Fatalf("engine %q", pa.Engine)
	}
	pa.Engine = ""
	if !reflect.DeepEqual(pa, pb) {
		t.Fatalf("the seam fields changed the profile:\n%+v\n%+v", pa, pb)
	}
	// absent, none of them is written back
	out, _ := json.Marshal(pd.Profiles["p"])
	for _, k := range []string{"engine", "build", "files", "options"} {
		if strings.Contains(string(out), `"`+k+`"`) {
			t.Errorf("%s written for a profile without it: %s", k, out)
		}
	}
}
