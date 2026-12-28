package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// Prefill needs the engine's cached count: a reported 0 is a count (every
// prompt token was read), and gets a prefill rate; a usage without the
// field gets none, decode still derived. The count is read from the
// OpenAI-style prompt_tokens_details.cached_tokens (or the Responses API's
// input_tokens_details.cached_tokens) by the wire mapping's OpenAI places.
func TestForwardDerivedPrefillNeedsTheCachedCount(t *testing.T) {
	const prefill, gap, n = 300 * time.Millisecond, 20 * time.Millisecond, 41
	zero := forwardDerived(t, derivedUpstream(t, prefill, gap, n, tokenEvent, usageTail(1000, 0, n)), true)
	if !zero.Derived.Prefill || zero.CachedTokens != 0 || zero.PromptPerSecond <= 1000 || zero.PromptPerSecond > 3334 {
		t.Errorf("cached_tokens 0: %+v, want a prefill rate of the 1000 tokens over at least 300 ms", zero)
	}
	absent := strings.Replace(usageTail(1000, 0, n), `,"prompt_tokens_details":{"cached_tokens":0}`, "", 1)
	if strings.Contains(absent, "cached") {
		t.Fatal(absent)
	}
	none := forwardDerived(t, derivedUpstream(t, prefill, gap, n, tokenEvent, absent), true)
	if none.Derived.Prefill || none.PromptPerSecond != -1 || none.CachedTokens != -1 || !none.Derived.Decode || none.InputTokens != 1000 {
		t.Errorf("no cached_tokens: %+v, want decode only", none)
	}
}

func TestOpenAIPlacesReadTheCachedCount(t *testing.T) {
	openai, err := wiremap.ParseUsage(nil)
	if err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{"usage":{"prompt_tokens":9,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":0}}}`: 0,
		`{"usage":{"prompt_tokens":9,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":7}}}`: 7,
		`{"usage":{"input_tokens":9,"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}`:       0,
		`{"usage":{"prompt_tokens":9,"completion_tokens":2}}`:                                             -1,
		`{"usage":{"prompt_tokens":9,"completion_tokens":2,"prompt_tokens_details":{}}}`:                  -1,
	} {
		if got := openai.Read([]byte(body)).TokensReused; got != want {
			t.Errorf("%s: cached %d, want %d", body, got, want)
		}
	}
}
