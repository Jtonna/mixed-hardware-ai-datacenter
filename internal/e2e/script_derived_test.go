package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestScriptProfileDerivedRates: a script profile whose engine streams
// token counts but no rates (the fake engine's OpenAI-style stream) gets
// decode and prefill tok/s in the request log, derived from Potluck's own
// timing and marked so in GET /api/requests (docs/script-profiles.md, "Derived rates").
func TestScriptProfileDerivedRates(t *testing.T) {
	script := strings.Replace(toyScript("ps5-a", "chat", 4000), `api = "chat", ready_timeout_s = 30)`,
		`api = "chat", ready_timeout_s = 30, usage = {})`, 1)
	if !strings.Contains(script, "usage = {}") {
		t.Fatal("the toy script changed")
	}
	c := startScriptCluster(t, "  toy-chat:\n    kind: script\n"+script,
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)

	// 41 tokens 25 ms apart after 300 ms: decode at most 40 tok/s; prefill
	// the 200 prompt tokens read (300 less 100 cached) over at least 300 ms.
	// The fake engine reports 300 prompt tokens for every streamed answer
	// (cmd/potluck-fake-agents, streamPromptTokens).
	status, body := c.post("/v1/chat/completions", `{"model":"toy-chat","stream":true,"messages":[{"role":"user","content":"hi"}],`+
		`"fake_delay_ms":300,"fake_stream_tokens":41,"fake_token_ms":25,"fake_cached_tokens":100}`)
	if status != 200 || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream: %d %s", status, body)
	}
	var row map[string]any
	c.waitFor("the streamed request's row", 10*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=toy-chat")
		if json.Unmarshal([]byte(b), &page) != nil {
			return false
		}
		for _, r := range page.Requests {
			if r["stream"] == true && r["status"] == "done" {
				row = r
				return true
			}
		}
		return false
	})
	num := func(k string) float64 { v, _ := row[k].(float64); return v }
	if num("tokens_in") != 300 || num("tokens_reused") != 100 || num("tokens_out") != 41 {
		t.Fatalf("counts: %v", row)
	}
	if d := num("decode_tps"); d <= 10 || d > 40.5 || row["decode_tps_derived"] != true {
		t.Errorf("decode: %v (row %v)", row["decode_tps"], row)
	}
	if p := num("prefill_tps"); p <= 0 || p > 667 || row["prefill_tps_derived"] != true {
		t.Errorf("prefill: %v (row %v)", row["prefill_tps"], row)
	}
	if row["first_token_from_data"] != nil {
		t.Errorf("a recognised stream marked first data: %v", row)
	}
	msg, _ := row["message"].(string)
	if !strings.Contains(msg, "decode tok/s derived by Potluck") || !strings.Contains(msg, "prefill tok/s derived by Potluck") {
		t.Errorf("message %q", msg)
	}

	// a JSON answer: no first-token time apart from its end, no rate
	if status, body := c.chat("toy-chat", false); status != 200 {
		t.Fatalf("chat: %d %s", status, body)
	}
	c.waitFor("the JSON request's row", 10*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=toy-chat")
		if json.Unmarshal([]byte(b), &page) != nil {
			return false
		}
		for _, r := range page.Requests {
			if r["stream"] != true && r["status"] == "done" {
				row = r
				return true
			}
		}
		return false
	})
	if row["decode_tps"] != nil || row["prefill_tps"] != nil || row["decode_tps_derived"] != nil || fmt.Sprint(row["tokens_out"]) != "5" {
		t.Errorf("JSON row: %v", row)
	}
}
