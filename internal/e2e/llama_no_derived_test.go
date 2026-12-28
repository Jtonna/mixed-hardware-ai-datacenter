package e2e

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestKindLlamaGetsNoDerivedRates: a kind: llama profile whose answer
// carries token counts and no timings stores no rate and no mark: rates
// are derived for script profiles only (docs/script-profiles.md, "Derived
// rates"; first review, must-fix 2: deriving for every profile passed
// every test, because the fake llama-server reported its own rates).
func TestKindLlamaGetsNoDerivedRates(t *testing.T) {
	// 41 chunks 20 ms apart: 800 ms of decode, over every floor
	c := withPS5(t, map[string]string{"FAKELLAMA_STREAM_CHUNKS": "41", "FAKELLAMA_STREAM_DELAY": "20ms", "FAKELLAMA_NO_TIMINGS": "1"})
	status, body := c.chat("tiny:2k", true)
	if status != 200 || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream: %d %s", status, body)
	}
	if strings.Contains(body, `"timings"`) {
		t.Fatalf("the answer reported timings: %s", body)
	}
	var row map[string]any
	c.waitFor("the streamed request's row", 10*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=" + url.QueryEscape("tiny:2k"))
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
	if n, _ := row["tokens_out"].(float64); n != 41 {
		t.Fatalf("tokens_out %v, want the reported 41 (row %v)", row["tokens_out"], row)
	}
	for _, k := range []string{"decode_tps", "prefill_tps", "decode_tps_derived", "prefill_tps_derived", "first_token_from_data", "message"} {
		if v := row[k]; v != nil { // absent or null
			t.Errorf("kind: llama row has %s = %v", k, v)
		}
	}
}
