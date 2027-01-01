package benchspec

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const recipeJSON = `{"id":"cold-load","name":"Cold load","inputs":{"ctx":8192,"placement":"any:2"},"phases":[{"type":"load"},{"type":"unload"}]}`

func TestPlacementForms(t *testing.T) {
	for in, want := range map[string]string{
		`"auto"`: "auto", `"all"`: "all", `"any:2"`: "any:2", `"nodes:pod-1,pod-4"`: "nodes:pod-1,pod-4",
		`{"any":3}`: "any:3", `{"all":true}`: "all", `{"auto":true}`: "auto", `{"nodes":["pod-2"]}`: "nodes:pod-2",
	} {
		var p Placement
		if err := json.Unmarshal([]byte(in), &p); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if p.String() != want {
			t.Errorf("%s: %q, want %q", in, p.String(), want)
		}
		b, _ := json.Marshal(p)
		if string(b) != `"`+want+`"` {
			t.Errorf("%s marshals to %s", in, b)
		}
	}
	for _, in := range []string{`"any:0"`, `"any:x"`, `"some"`, `{"any":2,"all":true}`, `{}`, `"nodes:"`, `{"nodes":["bad name!"]}`, `"any:17"`} {
		var p Placement
		err := json.Unmarshal([]byte(in), &p)
		if err == nil {
			err = p.Validate()
		}
		if err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}

// A stored recipe is read; a write of it, or of a group entry with inputs or a
// matrix, is refused.
func TestRecipesAreReadAndRefusedOnWrite(t *testing.T) {
	b := mustBench(t, recipeJSON)
	if !b.IsRecipe() || b.Inputs.Ctx != 8192 || b.Inputs.Place().String() != "any:2" {
		t.Fatalf("%+v", b.Inputs)
	}
	back, err := json.Marshal(b)
	if err != nil || !strings.Contains(string(back), `"inputs":{"ctx":8192,"placement":"any:2"}`) {
		t.Fatalf("%s %v", back, err)
	}
	for js, want := range map[string]string{
		recipeJSON: "profile is required",
		`{"id":"a","profile":"p","inputs":{"ctx":8192},"phases":[{"type":"load"}]}`: "inputs: recipes are not supported any more; name a profile",
		`{"id":"a","phases":[{"type":"load"}]}`:                                     "profile is required",
		`{"id":"a","profile":"p","recipe":"x","phases":[{"type":"load"}]}`:          "set by the runner",
		`{"id":"a","parallel":["x","y"],"inputs":{"ctx":8192}}`:                     "parallel step",
	} {
		if err := mustBench(t, js).Validate(profiles("p")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", js, err, want)
		}
	}
}

// A group: plain refs stay as they are, nested groups are spliced in, and a
// stored recipe stays one entry, without the entry's inputs or matrix.
func TestExpandGroup(t *testing.T) {
	recipe := mustBench(t, recipeJSON)
	fixed := mustBench(t, `{"id":"fixed","profile":"p","phases":[{"type":"load"}]}`)
	look := func(id string) (*Benchmark, bool) {
		switch id {
		case "cold-load":
			return recipe, true
		case "fixed":
			return fixed, true
		}
		return nil, false
	}
	inner, err := ParseSuiteJSON([]byte(`{"id":"inner","benchmarks":[{"benchmark":"cold-load","inputs":{"model":"m.gguf"}},"fixed"]}`))
	if err != nil {
		t.Fatal(err)
	}
	groups := func(id string) (*Suite, bool) { return inner, id == "inner" }
	top, err := ParseSuiteJSON([]byte(`{"id":"full","benchmarks":[{"group":"inner"},
		{"benchmark":"cold-load","matrix":{"model":["a.gguf","b.gguf"],"placement":["any:1","all"]}},"fixed"]}`))
	if err != nil {
		t.Fatal(err)
	}
	flat, err := ExpandGroup(top, look, groups)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, it := range flat.Benchmarks {
		if it.Inline != nil || it.Inputs != nil || it.Matrix != nil {
			t.Fatalf("%+v", it)
		}
		refs = append(refs, it.Ref)
	}
	if got := strings.Join(refs, " "); got != "cold-load fixed cold-load fixed" {
		t.Fatal(got)
	}
	// The source group is not changed, and its JSON form round-trips.
	b, _ := json.Marshal(top)
	if !strings.Contains(string(b), `{"group":"inner"}`) || !strings.Contains(string(b), `"matrix":{"model":["a.gguf","b.gguf"],"placement":["any:1","all"]}`) {
		t.Fatalf("json: %s", b)
	}
	back, err := ParseSuiteJSON(b)
	if err != nil || back.Benchmarks[1].Matrix == nil || back.Benchmarks[0].Group != "inner" {
		t.Fatalf("back: %v %+v", err, back)
	}
}

func TestGroupValidation(t *testing.T) {
	recipe := mustBench(t, recipeJSON)
	fixed := mustBench(t, `{"id":"fixed","profile":"p","phases":[{"type":"load"}]}`)
	look := func(id string) (*Benchmark, bool) {
		switch id {
		case "cold-load":
			return recipe, true
		case "fixed":
			return fixed, true
		}
		return nil, false
	}
	stored := map[string]*Suite{}
	groups := func(id string) (*Suite, bool) { s, ok := stored[id]; return s, ok }
	mk := func(js string) *Suite {
		s, err := ParseSuiteJSON([]byte(js))
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return s
	}
	stored["a"] = mk(`{"id":"a","benchmarks":[{"group":"b"}]}`)
	stored["b"] = mk(`{"id":"b","benchmarks":[{"group":"c"}]}`)
	stored["c"] = mk(`{"id":"c","benchmarks":["fixed"]}`)
	// A stored recipe may be named by id; the run refuses it.
	if err := mk(`{"id":"x","benchmarks":["cold-load","fixed"]}`).ValidateGroup(profiles("p"), look, groups); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ js, want string }{
		"missing group": {`{"id":"x","benchmarks":[{"group":"nope"}]}`, `"nope" is not a group`},
		"self":          {`{"id":"x","benchmarks":[{"group":"x"}]}`, "contains itself"},
		"cycle":         {`{"id":"c","benchmarks":[{"group":"a"}]}`, "contains itself"},
		"inputs":        {`{"id":"x","benchmarks":[{"benchmark":"cold-load","inputs":{"model":"m.gguf"}}]}`, "inputs: recipes are not supported any more; name a profile"},
		"matrix":        {`{"id":"x","benchmarks":[{"benchmark":"fixed","matrix":{"ctx":[4096]}}]}`, "matrix: recipes are not supported any more; name a profile"},
		"group inputs":  {`{"id":"x","benchmarks":[{"group":"c","inputs":{"ctx":4096}}]}`, "a group entry takes no inputs"},
		"both kinds":    {`{"id":"x","benchmarks":[{"group":"c","benchmark":"fixed"}]}`, "benchmark or group, not both"},
	} {
		err := mk(c.js).ValidateGroup(profiles("p"), look, groups)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// Validate (without a group lookup) refuses a group entry plainly.
	if err := mk(`{"id":"x","benchmarks":[{"group":"c"}]}`).Validate(profiles("p"), look); err == nil || !strings.Contains(err.Error(), "is not a group") {
		t.Errorf("plain validate: %v", err)
	}
	// Nesting deeper than MaxGroupDepth is refused.
	for i := 0; i < MaxGroupDepth+1; i++ {
		id := "d" + string(rune('a'+i))
		next := "d" + string(rune('a'+i+1))
		if i == MaxGroupDepth {
			stored[id] = mk(`{"id":"` + id + `","benchmarks":["fixed"]}`)
		} else {
			stored[id] = mk(`{"id":"` + id + `","benchmarks":[{"group":"` + next + `"}]}`)
		}
	}
	if err := mk(`{"id":"top","benchmarks":[{"group":"da"}]}`).ValidateGroup(profiles("p"), look, groups); err == nil || !strings.Contains(err.Error(), "deeper than") {
		t.Errorf("depth: %v", err)
	}
}

func TestGroupEntryYAML(t *testing.T) {
	var s Suite
	src := "id: y\nbenchmarks:\n  - fixed\n  - group: c\n  - benchmark: cold-load\n    inputs: {model: m.gguf, placement: any:2}\n    matrix:\n      ctx: [4096, 8192]\n"
	if err := yaml.Unmarshal([]byte(src), &s); err != nil {
		t.Fatal(err)
	}
	if s.Benchmarks[0].Ref != "fixed" || s.Benchmarks[1].Group != "c" || s.Benchmarks[2].Ref != "cold-load" || s.Benchmarks[2].Inputs.Placement.String() != "any:2" ||
		len(s.Benchmarks[2].Matrix.Ctx) != 2 {
		t.Fatalf("%+v", s.Benchmarks)
	}
}
