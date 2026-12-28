package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// AskOut is one seeded request's record.
type AskOut struct {
	Profile string `json:"profile"`
	Seed    int64  `json:"seed"`
	// Comparable: the same request gave the same output twice on the
	// same instance. When it did not, the profile's own settings make its
	// output vary and the result is "not comparable": the tool never
	// changes a sampling setting to make it so.
	Comparable bool     `json:"comparable"`
	Runs       []AskRun `json:"runs"`
	// OutputSHA256 is the sha256 of the first run's content, a NUL and its
	// reasoning_content: the API returns text, not token ids, so equal
	// text and equal token counts stand for equal tokens.
	OutputSHA256 string `json:"output_sha256"`
	Result       string `json:"result"` // comparable, not comparable
}

// AskRun is one request's answer.
type AskRun struct {
	OutputSHA256     string   `json:"output_sha256"`
	PromptTokens     int64    `json:"prompt_tokens"`
	CompletionTokens int64    `json:"completion_tokens"`
	FinishReason     string   `json:"finish_reason"`
	DecodeTokPerS    *float64 `json:"decode_tok_per_s"`  // timings.predicted_per_second, when reported
	PrefillTokPerS   *float64 `json:"prefill_tok_per_s"` // timings.prompt_per_second, when reported
}

// askBody is the request: the profile, the messages and the seed. No other
// field: sampling stays as the profile configures it. maxTokens (0: not
// sent) caps the length only.
func askBody(profile string, messages []any, seed, maxTokens int64) map[string]any {
	b := map[string]any{"model": profile, "messages": messages, "seed": seed, "stream": false}
	if maxTokens > 0 {
		b["max_tokens"] = maxTokens
	}
	return b
}

// readPrompt reads a prompt file: a JSON array of chat messages, or plain
// text sent as one user message.
func readPrompt(file string) ([]any, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if t := strings.TrimSpace(string(b)); strings.HasPrefix(t, "[") {
		var m []any
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("%s: %v", file, err)
		}
		return m, nil
	}
	return []any{map[string]any{"role": "user", "content": string(b)}}, nil
}

func askOnce(ctx context.Context, c *Client, body map[string]any) (AskRun, error) {
	var v map[string]any
	if err := c.Do(ctx, "POST", "/v1/chat/completions", nil, nil, body, &v); err != nil {
		return AskRun{}, err
	}
	ch := list(v["choices"])
	if len(ch) == 0 {
		return AskRun{}, fmt.Errorf("the answer has no choices")
	}
	msg := obj(obj(ch[0])["message"])
	h := sha256.Sum256([]byte(str(msg["content"]) + "\x00" + str(msg["reasoning_content"])))
	r := AskRun{OutputSHA256: hex.EncodeToString(h[:]), FinishReason: str(obj(ch[0])["finish_reason"])}
	u := obj(v["usage"])
	r.PromptTokens, _ = num(u["prompt_tokens"])
	r.CompletionTokens, _ = num(u["completion_tokens"])
	t := obj(v["timings"])
	if f, ok := fnum(t["predicted_per_second"]); ok {
		r.DecodeTokPerS = &f
	}
	if f, ok := fnum(t["prompt_per_second"]); ok {
		r.PrefillTokPerS = &f
	}
	return r, nil
}

// Ask sends the request twice to the loaded profile.
func Ask(ctx context.Context, c *Client, profile string, messages []any, seed, maxTokens int64) (*AskOut, error) {
	out := &AskOut{Profile: profile, Seed: seed}
	body := askBody(profile, messages, seed, maxTokens)
	for i := 0; i < 2; i++ {
		r, err := askOnce(ctx, c, body)
		if err != nil {
			return nil, err
		}
		out.Runs = append(out.Runs, r)
	}
	a, b := out.Runs[0], out.Runs[1]
	out.OutputSHA256 = a.OutputSHA256
	out.Comparable = a.OutputSHA256 == b.OutputSHA256 && a.CompletionTokens == b.CompletionTokens
	out.Result = "comparable"
	if !out.Comparable {
		out.Result = "not comparable"
	}
	return out, nil
}

// tokensProof compares the records of P and its twin.
func tokensProof(a, b *AskOut) (string, string) {
	switch {
	case !a.Comparable || !b.Comparable:
		return "not comparable", "the same request gave different output twice on one path: the profile's settings are not deterministic"
	case a.Seed != b.Seed:
		return "fail", fmt.Sprintf("seeds differ (%d vs %d)", a.Seed, b.Seed)
	case a.OutputSHA256 != b.OutputSHA256 || a.Runs[0].CompletionTokens != b.Runs[0].CompletionTokens || a.Runs[0].PromptTokens != b.Runs[0].PromptTokens:
		return "fail", fmt.Sprintf("output %s/%d tokens vs %s/%d tokens", short(a.OutputSHA256), a.Runs[0].CompletionTokens, short(b.OutputSHA256), b.Runs[0].CompletionTokens)
	}
	return "pass", fmt.Sprintf("seed %d: output %s, %d/%d tokens on both", a.Seed, short(a.OutputSHA256), a.Runs[0].PromptTokens, a.Runs[0].CompletionTokens)
}
