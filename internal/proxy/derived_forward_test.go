package proxy

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// derivedUpstream streams an OpenAI-style answer: a wait before the first
// token (prefill), then tokens events gap apart, then tail (the usage with
// the counts and, in some tests, the engine's own rates). event is one
// token's data.
func derivedUpstream(t *testing.T, prefill, gap time.Duration, tokens int, event, tail string) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		time.Sleep(prefill)
		for i := 0; i < tokens; i++ {
			if i > 0 {
				time.Sleep(gap)
			}
			io.WriteString(w, "data: "+event+"\n\n")
			fl.Flush()
		}
		io.WriteString(w, "data: "+tail+"\n\ndata: [DONE]\n\n")
		fl.Flush()
	}))
	t.Cleanup(up.Close)
	return up
}

// forwardDerived forwards one request to up with a script plan's usage
// mapping (the OpenAI places: wiremap.ParseUsage(nil)), as a script
// profile's request is.
func forwardDerived(t *testing.T, up *httptest.Server, derive bool) Result {
	t.Helper()
	openai, err := wiremap.ParseUsage(nil)
	if err != nil {
		t.Fatal(err)
	}
	return forwardWith(t, up, Options{Usage: openai, DeriveRates: derive})
}

func forwardWith(t *testing.T, up *httptest.Server, o Options) Result {
	t.Helper()
	o.Addr, o.Live = strings.TrimPrefix(up.URL, "http://"), &Live{}
	res := make(chan Result, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res <- Forward(w, r, o)
	}))
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return <-res
}

const (
	tokenEvent   = `{"choices":[{"index":0,"delta":{"content":"a"}}]}`
	unknownEvent = `{"frame":{"n":1}}`
)

func usageTail(in, cached, out int) string {
	return fmt.Sprintf(`{"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, in, out, cached)
}

// Forward with DeriveRates: an answer with counts and no rates gets both
// rates from the proxy's timing, marked derived; without DeriveRates (kind
// llama) nothing changes; a rate the engine reported wins.
func TestForwardDerivesMissingRates(t *testing.T) {
	const prefill, gap, n = 300 * time.Millisecond, 20 * time.Millisecond, 41
	up := derivedUpstream(t, prefill, gap, n, tokenEvent, usageTail(1000, 400, n))
	r := forwardDerived(t, up, true)
	if !r.Derived.Decode || !r.Derived.Prefill || r.FirstData || r.InputTokens != 1000 || r.CachedTokens != 400 || r.OutputTokens != n {
		t.Fatalf("derived %+v", r)
	}
	// decode: 40 tokens over at least 800 ms (a sleep is never shorter): at most 50 tok/s
	if r.TokensPerSecond <= 20 || r.TokensPerSecond > 50.5 {
		t.Errorf("derived decode %.1f tok/s, want about 50", r.TokensPerSecond)
	}
	// prefill: the 600 tokens read (1000 less 400 cached) over at least 300 ms
	if r.PromptPerSecond <= 600 || r.PromptPerSecond > 2000.5 {
		t.Errorf("derived prefill %.1f tok/s, want at most 2000", r.PromptPerSecond)
	}
	if r.PromptMS != -1 || r.PredictedMS != -1 {
		t.Errorf("derived rates set the engine's ms figures: %+v", r)
	}

	// The built-in readers (a plan without a usage mapping) read no cached
	// count from this answer: decode only, prefill left unknown.
	b := forwardWith(t, up, Options{DeriveRates: true})
	if !b.Derived.Decode || b.Derived.Prefill || b.CachedTokens != -1 || b.PromptPerSecond != -1 {
		t.Errorf("no cached count: %+v", b)
	}

	off := forwardDerived(t, up, false)
	if off.Derived != (DerivedRates{}) || off.TokensPerSecond != -1 || off.PromptPerSecond != -1 || off.OutputTokens != n {
		t.Errorf("DeriveRates off: %+v", off)
	}

	reported := derivedUpstream(t, prefill, gap, n, tokenEvent,
		strings.TrimSuffix(usageTail(1000, 400, n), "}")+`,"timings":{"prompt_per_second":4321.5,"predicted_per_second":77.5}}`)
	// a plan that maps the engine's rates (as lib/llama.star does), and the
	// built-in readers, which read llama-server's timings
	mapped, err := wiremap.ParseUsage(map[string][]string{wiremap.DecodeTPS: {"/timings/predicted_per_second"},
		wiremap.PrefillTPS: {"/timings/prompt_per_second"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []*wiremap.Usage{mapped, nil} {
		rr := forwardWith(t, reported, Options{Usage: u, DeriveRates: true})
		if rr.Derived != (DerivedRates{}) || rr.TokensPerSecond != 77.5 || rr.PromptPerSecond != 4321.5 {
			t.Errorf("mapping %v: the engine's rates must win: %+v", u != nil, rr)
		}
	}
	// one rate reported: nothing is derived (only an answer with counts
	// and no rate at all gets derived rates)
	for _, m := range []map[string][]string{{wiremap.DecodeTPS: {"/timings/predicted_per_second"}}, {wiremap.PrefillTPS: {"/timings/prompt_per_second"}}} {
		u, _ := wiremap.ParseUsage(m)
		rr := forwardWith(t, reported, Options{Usage: u, DeriveRates: true})
		if rr.Derived != (DerivedRates{}) || (rr.TokensPerSecond != 77.5 && rr.TokensPerSecond != -1) || (rr.PromptPerSecond != 4321.5 && rr.PromptPerSecond != -1) {
			t.Errorf("one rate reported (%v): %+v", m, rr)
		}
	}
}

// The floors: one token has no decode rate; a stream faster than the
// interval floors gets none; a prompt read wholly from the cache has no
// prefill rate; a JSON answer gets none.
func TestForwardDerivedFloors(t *testing.T) {
	one := forwardDerived(t, derivedUpstream(t, 300*time.Millisecond, 0, 1, tokenEvent, usageTail(500, 0, 1)), true)
	if one.Derived.Decode || one.TokensPerSecond != -1 || !one.Derived.Prefill {
		t.Errorf("one token: %+v", one)
	}
	fast := forwardDerived(t, derivedUpstream(t, 0, 0, 30, tokenEvent, usageTail(500, 0, 30)), true)
	if fast.Derived != (DerivedRates{}) || fast.TokensPerSecond != -1 || fast.PromptPerSecond != -1 {
		t.Errorf("a stream inside the floors: %+v", fast)
	}
	all := forwardDerived(t, derivedUpstream(t, 300*time.Millisecond, 20*time.Millisecond, 41, tokenEvent, usageTail(500, 500, 41)), true)
	if all.Derived.Prefill || all.PromptPerSecond != -1 || !all.Derived.Decode {
		t.Errorf("every prompt token reused: no prefill rate: %+v", all)
	}
	// 31 tokens over 600 ms: over the interval floor, under the token floor
	short := forwardDerived(t, derivedUpstream(t, 300*time.Millisecond, 20*time.Millisecond, 31, tokenEvent, usageTail(500, 0, 31)), true)
	if short.Derived.Decode || short.TokensPerSecond != -1 || !short.Derived.Prefill {
		t.Errorf("31 tokens: no decode rate, prefill kept: %+v", short)
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, `{"choices":[{"message":{"content":"hi there"}}],"usage":{"prompt_tokens":500,"completion_tokens":40}}`)
	}))
	defer up.Close()
	j := forwardDerived(t, up, true)
	if j.Stream || j.Derived != (DerivedRates{}) || j.TokensPerSecond != -1 || j.PromptPerSecond != -1 || j.OutputTokens != 40 {
		t.Errorf("a JSON answer: %+v", j)
	}
}

// A stream of no recognised shape: the first token is the first data event
// (firsttoken.go), and the result says so.
func TestForwardDerivedFromFirstData(t *testing.T) {
	r := forwardDerived(t, derivedUpstream(t, 300*time.Millisecond, 20*time.Millisecond, 41, unknownEvent, usageTail(800, 0, 41)), true)
	if !r.FirstData || !r.Derived.Decode || !r.Derived.Prefill {
		t.Errorf("first data stands in: %+v", r)
	}
	k := forwardDerived(t, derivedUpstream(t, 300*time.Millisecond, 20*time.Millisecond, 41, tokenEvent, usageTail(800, 0, 41)), true)
	if k.FirstData {
		t.Errorf("a recognised stream is marked first data: %+v", k)
	}
}

// DeriveRates on its own: the floors and the counts.
func TestDeriveRatesRule(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	for _, c := range []struct {
		name                    string
		in, reused, out         int
		sent, first, last       time.Time
		wantPrefill, wantDecode float64
	}{
		{"both", 1000, 200, 101, at(0), at(400), at(2400), 2000, 50},
		{"reused not reported: no prefill", 1000, -1, 41, at(0), at(500), at(1500), 0, 40},
		{"one token", 1000, 0, 1, at(0), at(500), at(500), 2000, 0},
		{"under the token floor", 1000, 0, 31, at(0), at(500), at(1500), 2000, 0},
		{"at the token floor", 1000, 0, 32, at(0), at(500), at(1500), 2000, 31},
		{"decode span under the floor", 1000, 0, 41, at(0), at(500), at(599), 2000, 0},
		{"decode span at the floor", 1000, 0, 41, at(0), at(500), at(600), 2000, 400},
		{"prefill span under the floor", 1000, 0, 41, at(0), at(49), at(1049), 0, 40},
		{"no first token", 1000, 0, 41, at(0), time.Time{}, at(1000), 0, 0},
		{"no send time", 1000, 0, 41, time.Time{}, at(500), at(1500), 0, 40},
		{"counts unknown", -1, -1, -1, at(0), at(500), at(1500), 0, 0},
		{"every token reused", 1000, 1000, 41, at(0), at(500), at(1500), 0, 40},
		{"more reused than sent", 1000, 1200, 41, at(0), at(500), at(1500), 0, 40},
		{"clock went back", 1000, 0, 41, at(500), at(0), at(-100), 0, 0},
	} {
		p, d := DeriveRates(c.in, c.reused, c.out, c.sent, c.first, c.last)
		if math.Abs(p-c.wantPrefill) > 1e-9 || math.Abs(d-c.wantDecode) > 1e-9 {
			t.Errorf("%s: prefill %v decode %v, want %v %v", c.name, p, d, c.wantPrefill, c.wantDecode)
		}
	}
}
