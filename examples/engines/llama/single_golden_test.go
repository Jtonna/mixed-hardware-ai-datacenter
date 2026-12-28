package llama_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// The plans profiles/single.star makes for the committed fixtures, as the
// live twin uses it (the CL table in the script, ready_timeout_s and build
// options set), are fixed in a golden file written before the script could
// read engine_settings. Set POTLUCK_UPDATE_GOLDEN=1 to write it again.
func TestSingleGoldenPlans(t *testing.T) {
	cases, _ := profileCases(t)
	_, _, facts, _ := singleFleet()
	out := map[string]any{}
	for _, c := range cases {
		for _, committed := range []bool{true, false} {
			src := singleScript(t, c.cfg)
			key := c.String()
			if committed {
				src, key = singleScript(t, nil), c.input+" | "+c.name+" | committed CL"
			}
			pl, err := script.Run(t.Context(), src, script.Request{Profile: "twin", Model: "twin", Options: singleOptions(c.p, 6841)},
				&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
			if err != nil {
				out[key] = "error: " + err.Error()
				continue
			}
			out[key] = pl
		}
	}
	got, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "single_plans.golden.json")
	if os.Getenv("POTLUCK_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got)+"\n" {
		t.Fatalf("single.star plans changed for %d cases (POTLUCK_UPDATE_GOLDEN=1 rewrites; only when the change is intended)", len(out))
	}
	if len(out) < 144 {
		t.Fatalf("%d plans, want at least 144: the test's input shrank", len(out))
	}
}
