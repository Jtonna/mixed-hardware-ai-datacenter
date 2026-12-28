package proxy

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// A usage mapping that reads the engine's decode and prefill times but no
// rate: the rates come from those times (completion_tokens / decode_ms,
// the tokens read / prefill_ms), as the engine and the hourly totals count
// them, not from the proxy's timestamps, and are not marked derived. One
// engine time is enough to keep the proxy from deriving the other rate
// from its timing (first review, should-fix 5).
func TestForwardRatesFromEngineTimes(t *testing.T) {
	const prefill, gap, n = 300 * time.Millisecond, 20 * time.Millisecond, 41
	mapped, err := wiremap.ParseUsage(map[string][]string{
		wiremap.DecodeMS:  {"/timings/predicted_ms"},
		wiremap.PrefillMS: {"/timings/prompt_ms"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tail := func(timings string) string {
		return strings.TrimSuffix(usageTail(1000, 400, n), "}") + `,"timings":{` + timings + `}}`
	}
	// the engine says 41 tokens in 205 ms (200 tok/s) and 600 read in 120 ms
	// (5000 tok/s); the proxy's timing would say about 50 and 2000
	both := forwardWith(t, derivedUpstream(t, prefill, gap, n, tokenEvent, tail(`"predicted_ms":205,"prompt_ms":120`)),
		Options{Usage: mapped, DeriveRates: true})
	if both.Derived != (DerivedRates{}) || math.Abs(both.TokensPerSecond-200) > 1e-9 || math.Abs(both.PromptPerSecond-5000) > 1e-9 {
		t.Errorf("both engine times: decode %.1f prefill %.1f derived %+v, want 200 and 5000 from the engine, unmarked",
			both.TokensPerSecond, both.PromptPerSecond, both.Derived)
	}
	dec := forwardWith(t, derivedUpstream(t, prefill, gap, n, tokenEvent, tail(`"predicted_ms":205`)),
		Options{Usage: mapped, DeriveRates: true})
	if dec.Derived != (DerivedRates{}) || math.Abs(dec.TokensPerSecond-200) > 1e-9 || dec.PromptPerSecond != -1 {
		t.Errorf("decode time only: decode %.1f prefill %.1f derived %+v, want 200, no prefill rate",
			dec.TokensPerSecond, dec.PromptPerSecond, dec.Derived)
	}
	// a JSON answer gets the engine's figure too: it is not timing
	j := forwardWith(t, jsonUpstream(t, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":10,"completion_tokens":40},"timings":{"predicted_ms":400}}`),
		Options{Usage: mapped, DeriveRates: true})
	if j.Stream || math.Abs(j.TokensPerSecond-100) > 1e-9 || j.Derived != (DerivedRates{}) {
		t.Errorf("JSON with an engine time: %+v", j)
	}
	// kind llama (DeriveRates off) is left as it was
	off := forwardWith(t, derivedUpstream(t, prefill, gap, n, tokenEvent, tail(`"predicted_ms":205`)), Options{Usage: mapped})
	if off.TokensPerSecond != -1 {
		t.Errorf("DeriveRates off: %+v", off)
	}
}

func jsonUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
	t.Cleanup(up.Close)
	return up
}
