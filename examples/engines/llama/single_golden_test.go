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
//
// With R8, single.star's plans also carry the llama library's
// request_defaults and usage (REQUEST_DEFAULTS and USAGE in
// lib/llama.star). Every plan must carry exactly the values below, written
// once here; they are then cleared and the rest must equal the golden,
// which was written before either key existed and is unchanged.
func TestSingleGoldenPlans(t *testing.T) {
	cases, _ := profileCases(t)
	checked := 0
	var r5 r5Fields // r5fields_test.go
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
			if d, u := mustJSON(t, pl.RequestDefaults), mustJSON(t, pl.Usage); d != wantRequestDefaults || u != wantUsage {
				t.Errorf("%s: request_defaults %s usage %s\nwant request_defaults %s usage %s", key, d, u, wantRequestDefaults, wantUsage)
			}
			checked++
			pl.RequestDefaults, pl.Usage = nil, nil
			r5.check(t, key, &pl)
			out[key] = pl
		}
	}
	if checked == 0 {
		t.Fatal("no plan to check request_defaults and usage on")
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

// wantRequestDefaults and wantUsage are the request_defaults and usage
// single.star's plans carry: REQUEST_DEFAULTS and USAGE of lib/llama.star,
// as JSON. A change there must change these too. REQUEST_DEFAULTS is empty
// (no request_defaults in the plan): a twin sends what kind llama sends.
const (
	wantRequestDefaults = `null`
	wantUsage           = `{"decode_ms":["/timings/predicted_ms"],"decode_tps":["/timings/predicted_per_second"],"prefill_ms":["/timings/prompt_ms"],"prefill_tps":["/timings/prompt_per_second"],"tokens_in":["/usage/prompt_tokens","/usage/input_tokens","/timings/prompt_n + /timings/cache_n"],"tokens_out":["/usage/completion_tokens","/usage/output_tokens","/timings/predicted_n"],"tokens_reused":["/timings/cache_n"]}`
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
