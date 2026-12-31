package llama_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/tailreplay"
)

// The library's REQUEST_DEFAULTS (empty), LIVE_TIMINGS and USAGE
// (lib/llama.star) against the scheduler's built-in llama handling of
// requests (proxy AddTimingsPerToken) and responses (extractUsage,
// extractTimings), and profiles/single.star's plans before and after it
// began to use them.

var updateSingleGolden = flag.Bool("update-single-plans-golden", false, "rewrite testdata/single_plans_golden.json from this build")

const singlePlansGolden = "testdata/single_plans_golden.json"

// singlePlan is single.star's plan for the twin profile: its
// request_defaults and usage are the library's.
func singlePlan(t *testing.T) script.Plan {
	t.Helper()
	_, _, facts, _ := singleFleet()
	pl, err := runSingle(t, singleScript(t, nil), singleOptions(twinProfile(t), 6841), facts)
	if err != nil {
		t.Fatal(err)
	}
	if pl.RequestDefaults != nil || pl.Usage == nil {
		t.Fatalf("single.star's plan: request_defaults %v (want none: a twin sends what kind llama sends), usage %v", pl.RequestDefaults, pl.Usage)
	}
	return pl
}

// liveTimingsPlan is single.star's plan with request_defaults =
// LIVE_TIMINGS, the library's opt-in for timings on every event.
func liveTimingsPlan(t *testing.T) script.Plan {
	t.Helper()
	src := singleScript(t, nil)
	out := strings.Replace(strings.Replace(src, `"REQUEST_DEFAULTS",`, `"LIVE_TIMINGS",`, 1),
		"request_defaults = REQUEST_DEFAULTS", "request_defaults = LIVE_TIMINGS", 1)
	if strings.Count(out, "LIVE_TIMINGS") != strings.Count(src, "LIVE_TIMINGS")+2 {
		t.Fatal("single.star no longer loads and passes REQUEST_DEFAULTS")
	}
	_, _, facts, _ := singleFleet()
	pl, err := runSingle(t, out, singleOptions(twinProfile(t), 6841), facts)
	if err != nil {
		t.Fatal(err)
	}
	if pl.RequestDefaults == nil {
		t.Fatalf("LIVE_TIMINGS gave no request_defaults: %+v", pl)
	}
	return pl
}

// The same recorded tails through the built-in reader (a kind: llama
// profile's requests) and through the library's usage mapping (its script
// twin's): every request-log field, after every chunk, the same. The one
// tail that differs is the shape the library notes llama-server never
// sends.
func TestLibraryUsageMatchesTheBuiltInReader(t *testing.T) {
	pl := singlePlan(t)
	// The one excluded case, synthetic: a usage object with neither
	// prompt_tokens nor input_tokens beside timings with cache_n > 0. The
	// built-in reader adds cache_n only when there is no usage object at
	// all (prompt_n alone here); a pointer mapping cannot express "only when
	// that object is absent", so USAGE gives prompt_n + cache_n. llama-server
	// never sends this shape (its usage always has prompt_tokens), so no
	// figure on live differs; only tokens_in is apart, checked below.
	knownApart := map[string]bool{"json usage without prompt tokens, timings with cache": true}
	gos := openGo(t, "usage")
	same, apart := 0, 0
	for _, tail := range tailreplay.Corpus() {
		req := `{"model":"m","messages":[]}`
		if tail.SSE() {
			req = `{"model":"m","stream":true,"messages":[]}`
		}
		var builtIn tailreplay.Record
		if err := json.Unmarshal([]byte(gos.says(t, tail.Name, liveUsage(t, tail, req))[0].(string)), &builtIn); err != nil {
			t.Fatal(err)
		}
		mapped := tailreplay.Replay(t, tail, req, proxy.Options{Usage: pl.Usage})
		switch {
		case reflect.DeepEqual(builtIn, mapped):
			same++
			if knownApart[tail.Name] {
				t.Errorf("%s: no longer apart; drop it from knownApart", tail.Name)
			}
		case knownApart[tail.Name]:
			apart++
			builtIn.InputTokens, mapped.InputTokens = 0, 0 // the one field apart
			if !reflect.DeepEqual(builtIn, mapped) {
				t.Errorf("%s: more than tokens_in apart:\n built-in %+v\n mapped   %+v", tail.Name, builtIn, mapped)
			}
		default:
			t.Errorf("%s:\n built-in %+v\n mapped   %+v", tail.Name, builtIn, mapped)
		}
	}
	t.Logf("%d tails the same, %d known apart", same, apart)
	if same < 39 || apart != len(knownApart) {
		t.Fatalf("%d tails the same (want at least 39), %d known apart (want %d): the corpus shrank", same, apart, len(knownApart))
	}
}

// The library's LIVE_TIMINGS rewrite a request body exactly as the
// built-in live-timings rewrite does, byte for byte, and leave alone what
// it leaves alone.
func TestLibraryLiveTimingsMatchTheBuiltInRewrite(t *testing.T) {
	pl := liveTimingsPlan(t)
	bodies := []string{
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		"  \n{ \"model\" : \"m\", \"stream\" : true , \"n\": 1.50}",
		`{"model":"m","stream":false,"messages":[]}`,
		`{"model":"m","messages":[]}`,
		`{"model":"m","stream":"true","messages":[]}`,
		`{"model":"m","stream":true,"timings_per_token":false}`,
		`{"model":"m","stream":true,"timings_per_token":true}`,
		`{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[]}`,
		`{"model":"m","messages":[{"stream":true}]}`,
		`{"model":"m","stream":true,"stream":false}`,
		`{"model":"m","stream":true}  x`,
	}
	gos := openGo(t, "live-timings")
	same := 0
	for _, b := range bodies {
		a := gos.says(t, b, liveTimings(t, b)...)
		want, wantOK := a[0].(string), a[1].(bool)
		got, gotOK := rewritten(t, b, func(e *proxy.Extracted) bool { return e.ApplyDefaults(pl.RequestDefaults) })
		if got != want || gotOK != wantOK {
			t.Errorf("%q: library %q %v, built-in %q %v", b, got, gotOK, want, wantOK)
			continue
		}
		same++
	}
	if same != len(bodies) {
		t.Fatalf("%d of %d bodies the same", same, len(bodies))
	}
}

// rewritten is body b as a request's body after rewrite, and whether it
// was changed.
func rewritten(t *testing.T, b string, rewrite func(*proxy.Extracted) bool) (string, bool) {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	ex, err := proxy.Extract(r, proxy.Limits{})
	if err != nil {
		return "refused: " + err.Error(), false
	}
	ok := rewrite(ex)
	var out bytes.Buffer
	out.ReadFrom(ex.Body)
	if ok && ex.BufferedBytes() != int64(out.Len()) {
		t.Fatalf("%q: %d bytes buffered, %d in the body", b, ex.BufferedBytes(), out.Len())
	}
	return out.String(), ok
}

// single.star's plans for every profile of the committed cases, under
// every settings variant, against the golden written before it used the
// library's request_defaults and usage: everything else identical, and
// those two are the library's.
func TestSinglePlansUnchangedButForTheProxy(t *testing.T) {
	cases := profileCases(t)
	_, _, facts, _ := singleFleet()
	type rec struct {
		Case string         `json:"case"`
		Plan map[string]any `json:"plan,omitempty"`
		Err  string         `json:"err,omitempty"`
	}
	var got []rec
	var wantDefaults, wantUsage []byte
	var r5 r5Fields
	for _, c := range cases {
		pl, err := runSingle(t, singleScript(t, &c.cl), singleOptions(c.p, 6841), facts)
		if err != nil {
			got = append(got, rec{Case: c.String(), Err: err.Error()})
			continue
		}
		b, _ := json.Marshal(pl)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		d, _ := json.Marshal(m["request_defaults"])
		u, _ := json.Marshal(m["usage"])
		if wantDefaults == nil {
			wantDefaults, wantUsage = d, u
		}
		if !bytes.Equal(d, wantDefaults) || !bytes.Equal(u, wantUsage) {
			t.Errorf("%s: request_defaults %s usage %s, not the library's", c, d, u)
		}
		delete(m, "request_defaults")
		delete(m, "usage")
		r5.checkMap(t, c.String(), m) // r5fields_test.go
		got = append(got, rec{Case: c.String(), Plan: m})
	}
	if *updateSingleGolden {
		b, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(singlePlansGolden, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if string(wantDefaults) != `null` || !strings.Contains(string(wantUsage), `"decode_tps":["/timings/predicted_per_second"]`) {
		t.Fatalf("request_defaults %s, usage %s", wantDefaults, wantUsage)
	}
	b, err := os.ReadFile(singlePlansGolden)
	if err != nil {
		t.Fatal(err)
	}
	var want []rec
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(want) != len(got) || len(got) < 90 {
		t.Fatalf("%d plans, golden has %d (want at least 90)", len(got), len(want))
	}
	planned := 0
	for i := range got {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		if !bytes.Equal(g, w) {
			t.Errorf("%s:\n got  %s\n want %s", got[i].Case, g, w)
		}
		if got[i].Err == "" {
			planned++
		}
	}
	t.Logf("%d plans, %d of them planned", len(got), planned)
}
