package config

import (
	"slices"
	"strings"
	"testing"
)

// An import of an older file keeps what can still be written of its bench
// block: recipes, entries with inputs or a matrix and the cold option of a
// load phase are left out, each with a note.
func TestImportLeavesOutRecipesMatricesAndColdLoads(t *testing.T) {
	y := `
data_dir: /data
profiles:
  p1: {cmd: "engine --port ${PORT}", kind: command, needs_mib: 100}
  p2: {cmd: "engine --port ${PORT}", kind: command, needs_mib: 100}
bench:
  benchmarks:
    - id: plain
      profile: p1
      phases:
        - {type: load, cold: true}
        - {type: requests, requests: [{prompt: hi}]}
    - id: second
      profile: p2
      phases:
        - {type: load}
    - id: recipe
      inputs: {model: m.gguf}
      requests: [{prompt: hi}]
    - id: both
      parallel: [plain, recipe]
  suites:
    - id: mixed
      benchmarks:
        - plain
        - recipe
        - {benchmark: plain, matrix: {ctx: [1024]}}
        - {benchmark: recipe, inputs: {model: m.gguf}}
        - {group: recipes-only}
    - id: recipes-only
      benchmarks: [recipe]
    - id: inline
      benchmarks:
        - {parallel: [plain, recipe]}
        - {parallel: [plain, recipe, second]}
`
	imp, err := ParseYAMLImport([]byte(y), Bootstrap{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(imp.Benchmarks) != 2 || imp.Benchmarks[0].ID != "plain" || imp.Benchmarks[0].Phases[0].Cold != nil {
		t.Fatalf("benchmarks: %+v", imp.Benchmarks)
	}
	if len(imp.Suites) != 2 || imp.Suites[0].ID != "mixed" || len(imp.Suites[0].Benchmarks) != 1 || imp.Suites[0].Benchmarks[0].Ref != "plain" {
		t.Fatalf("suites: %+v", imp.Suites)
	}
	if in := imp.Suites[1].Benchmarks; len(in) != 1 || in[0].Inline == nil || !slices.Equal(in[0].Inline.Parallel, []string{"plain", "second"}) {
		t.Fatalf("inline parallel entries: %+v", in)
	}
	all := strings.Join(imp.Notes, "\n")
	for _, want := range []string{
		`bench benchmark "plain": phases[0]: cold left out`,
		`bench benchmark "recipe" left out`,
		`bench benchmark "both" left out`,
		`bench group "mixed": entry for benchmark "recipe" left out`,
		`bench group "mixed": benchmarks[2] left out`,
		`bench group "mixed": benchmarks[3] left out`,
		`bench group "mixed": entry for group "recipes-only" left out`,
		`bench group "recipes-only" left out`,
		`bench group "inline": benchmarks[0] left out`,
		`bench group "inline": benchmarks[1]: its recipe members left out`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("no note %q in:\n%s", want, all)
		}
	}
	// Reading the file as it is, not as an import, still refuses it.
	if _, err := Parse([]byte(y)); err == nil {
		t.Error("Parse took a file that holds a recipe")
	}
}
