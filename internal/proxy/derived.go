package proxy

import "time"

// Derived rates: an engine that reports token counts but no rates (most
// OpenAI-style servers) still gets decode and prefill tok/s in the request
// log, from the proxy's own timing of the stream. A rate the engine
// reported always wins; these fill only what it left out, and only when
// the caller asks (Options.DeriveRates, for profiles that are not
// kind: llama). They are marked as derived all the way to the request log.
//
//   - Decode: the tokens after the first one, over the time from the first
//     token to the last read of the stream: (tokens_out - 1) / (last -
//     first). The first token closes the prompt; the other tokens_out - 1
//     each took one decode step in that interval. tokens_out is the
//     engine's own count, so reasoning tokens are in it as the engine
//     counts them (OpenAI's completion_tokens includes them).
//   - Prefill: the prompt tokens the engine read (tokens_in minus the
//     reused ones it reported), over the time from sending the request to
//     the first token. Only when the engine reports the reused (cached)
//     count, 0 included: without it a prompt served from the cache would
//     count as read, and the rate could be many times too high. That
//     interval also holds the network, the engine's queue and the first
//     token's own step, so the rate is a lower bound; on a short prompt
//     those dominate, and the interval floor leaves it out.
//
// Neither is derived for a JSON answer (it has no first-token time apart
// from its end), for an answer that failed or was cut, below
// MinDecodeTokens, or over an interval below its floor: a tiny interval
// gives a rate that is mostly noise.

// Floors below which no rate is derived.
const (
	MinDecodeTokens   = 2 // one token has no decode interval
	MinDecodeInterval = 100 * time.Millisecond
	MinPrefillTokens  = 1
	MinPrefillSpan    = 50 * time.Millisecond
)

// DerivedRates says which of a Result's rates the proxy derived.
type DerivedRates struct {
	Prefill, Decode bool
}

// deriveRates fills res's missing rates from live's timing.
func deriveRates(res *Result, live *Live) {
	if live == nil {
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
	if res.PromptPerSecond < 0 && prefill > 0 {
		res.PromptPerSecond, res.Derived.Prefill = prefill, true
	}
	if res.TokensPerSecond < 0 && decode > 0 {
		res.TokensPerSecond, res.Derived.Decode = decode, true
	}
}

// DeriveRates is the rule above on its own: the prompt tokens (every one),
// the reused ones (below 0: not reported, so no prefill rate) and the
// output tokens, the time
// the request was sent, the first token's time and the last read's. A
// rate that cannot be derived is 0.
func DeriveRates(in, reused, out int, sent, first, last time.Time) (prefillTPS, decodeTPS float64) {
	if first.IsZero() {
		return 0, 0
	}
	if out >= MinDecodeTokens && !last.IsZero() {
		if d := last.Sub(first); d >= MinDecodeInterval {
			decodeTPS = float64(out-1) / d.Seconds()
		}
	}
	read := in - reused
	if in >= 0 && reused >= 0 && read >= MinPrefillTokens && !sent.IsZero() {
		if d := first.Sub(sent); d >= MinPrefillSpan {
			prefillTPS = float64(read) / d.Seconds()
		}
	}
	return prefillTPS, decodeTPS
}
