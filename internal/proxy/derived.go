package proxy

import "time"

// Derived rates: an engine that reports token counts but no rates (most
// OpenAI-style servers) still gets decode and prefill tok/s in the request
// log, from the proxy's own timing of the stream (release review of the
// derived-rates change; docs/script-profiles.md, "Derived rates"). Only
// when the caller asks (Options.DeriveRates: script profiles, never kind
// llama), and only when the answer reported token counts and no rate at
// all: a rate the engine reported is never overwritten, and an answer
// with one rate gets no other. They are marked as derived all the way to
// the request log.
//
//   - Decode: (completion_tokens - 1) / (last_token_at - first_token_at).
//     The first token arrives at first_token_at, so the interval covers
//     the tokens after it. last_token_at is the read that ended the last
//     generated token: the usage event, [DONE] and keep-alives after it
//     are not decode time. completion_tokens is the engine's own count,
//     reasoning tokens included as it counts them (OpenAI's
//     completion_tokens includes them).
//   - Prefill: (prompt_tokens - cached_tokens) / (first_token_at -
//     sent_at), sent_at being when the request went to the model server.
//     The cached tokens are not read, so they are taken out; a prefill
//     rate is derived only when the engine reports that count (0
//     included): without it a prompt served from the cache would count as
//     read, and the rate would be many times too high (the differential:
//     derived_test.go). The interval also holds the network, the engine's
//     queue and the first token's own step: the rate is a lower bound.
//
// Neither is derived for a JSON answer (its only time is its end), for an
// answer that failed or was cut, or over an interval below its floor: a
// tiny interval gives a rate that is mostly noise. No decode is derived
// below MinDecodeTokens (a short answer's count can hold a token the
// stream never carried); prefill still is.

// Floors below which no rate is derived.
const (
	// Below 32 completion tokens no decode rate is stored: an answer that
	// ends at a stop token the engine counts but does not stream misses
	// that step (and any slow end of the engine's) from the interval, and
	// on the recorded 21-token answers that was up to +47 %; from 32
	// tokens on the worst was +0.6 % (derived_test.go).
	MinDecodeTokens   = 32
	MinDecodeInterval = 100 * time.Millisecond
	MinPrefillTokens  = 1
	MinPrefillSpan    = 50 * time.Millisecond
)

// DerivedRates says which of a Result's rates the proxy derived.
type DerivedRates struct {
	Prefill, Decode bool
}

// ratesFromEngineTimes fills a rate the answer did not report from the
// engine's own time for it, when the usage mapping read one (decode_ms,
// prefill_ms): decode is completion_tokens / decode_ms, prefill the tokens
// read (prompt_tokens - cached_tokens, so only with a cached count) /
// prefill_ms. That is the engine's figure, as llama-server's own rates and
// the hourly totals (decode_tokens / decode_ms) count it, so it is not
// marked derived, and a rate filled here keeps the proxy from deriving
// the other one from its timing: engine data wins (first review,
// should-fix 5).
func ratesFromEngineTimes(res *Result) {
	if res.TokensPerSecond < 0 && res.PredictedMS > 0 && res.OutputTokens > 0 {
		res.TokensPerSecond = float64(res.OutputTokens) * 1000 / res.PredictedMS
	}
	if read := res.InputTokens - res.CachedTokens; res.PromptPerSecond < 0 && res.PromptMS > 0 &&
		res.InputTokens >= 0 && res.CachedTokens >= 0 && read > 0 {
		res.PromptPerSecond = float64(read) * 1000 / res.PromptMS
	}
}

// deriveRates fills res's rates from live's timing when the answer
// reported counts and no rate.
func deriveRates(res *Result, live *Live) {
	if live == nil || res.PromptPerSecond >= 0 || res.TokensPerSecond >= 0 {
		return
	}
	at := func(ns int64) time.Time {
		if ns == 0 {
			return time.Time{}
		}
		return time.Unix(0, ns)
	}
	prefill, decode := DeriveRates(res.InputTokens, res.CachedTokens, res.OutputTokens,
		at(live.sentNS.Load()), at(live.firstNS.Load()), at(live.lastNS.Load()))
	if prefill > 0 {
		res.PromptPerSecond, res.Derived.Prefill = prefill, true
	}
	if decode > 0 {
		res.TokensPerSecond, res.Derived.Decode = decode, true
	}
}

// DeriveRates is the rule above on its own: the prompt tokens (every one),
// the cached ones (below 0: not reported, so no prefill rate), the
// completion tokens, sent_at, first_token_at and last_token_at. A rate
// that cannot be derived is 0.
func DeriveRates(prompt, cached, completion int, sent, first, last time.Time) (prefillTPS, decodeTPS float64) {
	if first.IsZero() {
		return 0, 0
	}
	if completion >= MinDecodeTokens && !last.IsZero() {
		if d := last.Sub(first); d >= MinDecodeInterval {
			decodeTPS = float64(completion-1) / d.Seconds()
		}
	}
	read := prompt - cached
	if prompt >= 0 && cached >= 0 && read >= MinPrefillTokens && !sent.IsZero() {
		if d := first.Sub(sent); d >= MinPrefillSpan {
			prefillTPS = float64(read) / d.Seconds()
		}
	}
	return prefillTPS, decodeTPS
}
