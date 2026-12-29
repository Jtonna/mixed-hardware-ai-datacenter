package e2e

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestScriptRequestDefaultsWithoutLiveTimings: a script plan's
// request_defaults reach its engine with requests_live_timings off (the
// default here): the setting is the built-in kind: llama rewrite's alone
// (docs/script-profiles.md, "Request defaults"). Only a stream is
// rewritten; a benchmark's request gets them too. The fake engine
// marks its usage event when the request asked for include_usage.
func TestScriptRequestDefaultsWithoutLiveTimings(t *testing.T) {
	script := strings.Replace(toyScript("ps5-a", "chat", 4000), `api = "chat", ready_timeout_s = 30)`,
		`api = "chat", ready_timeout_s = 30, usage = {}, request_defaults = {"/stream_options/include_usage": True})`, 1)
	if !strings.Contains(script, "request_defaults") {
		t.Fatal("the toy script changed")
	}
	c := startScriptCluster(t, "  toy-chat:\n    kind: script\n"+script,
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	stream := `{"model":"toy-chat","stream":true,"messages":[{"role":"user","content":"hi"}],"fake_stream_tokens":3}`
	status, body := c.post("/v1/chat/completions", stream)
	if status != 200 || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream: %d %s", status, body)
	}
	if !strings.Contains(body, `"fake_include_usage":true`) {
		t.Errorf("the plan's request default did not reach the engine with requests_live_timings off:\n%s", body)
	}
	// a client's own false is kept
	status, body = c.post("/v1/chat/completions", strings.Replace(stream, `"stream":true,`, `"stream":true,"stream_options":{"include_usage":false},`, 1))
	if status != 200 || strings.Contains(body, "fake_include_usage") {
		t.Errorf("the client's include_usage false was overridden: %d %s", status, body)
	}
	// a benchmark's request gets them too: it measures what every client
	// of the profile gets
	req, _ := http.NewRequest("POST", c.url+"/v1/chat/completions", strings.NewReader(stream))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Bench-Run", "run-1")
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if code, b := resp.StatusCode, string(raw); code != 200 || !strings.Contains(b, `"fake_include_usage":true`) {
		t.Errorf("a benchmark request did not get the profile's request default: %d %s", code, b)
	}
}

// defaultsCluster is a toy chat profile whose plan sets
// /stream_options/include_usage, with requests_live_timings off.
func defaultsCluster(t *testing.T) *scriptCluster {
	script := strings.Replace(toyScript("ps5-a", "chat", 4000), `api = "chat", ready_timeout_s = 30)`,
		`api = "chat", ready_timeout_s = 30, usage = {}, request_defaults = {"/stream_options/include_usage": True})`, 1)
	if !strings.Contains(script, "request_defaults") {
		t.Fatal("the toy script changed")
	}
	return startScriptCluster(t, "  toy-chat:\n    kind: script\n"+script,
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
}

// engineBody sends body to /v1/chat/completions (as a benchmark's request
// when bench is set) and returns the body the fake engine received.
func engineBody(t *testing.T, c *scriptCluster, body string, bench bool) string {
	t.Helper()
	req, _ := http.NewRequest("POST", c.url+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bench {
		req.Header.Set("X-Bench-Run", "run-1")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	got, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Fake-Request-Body"))
	if resp.StatusCode != 200 || err != nil || len(got) == 0 {
		t.Fatalf("%d %v %s", resp.StatusCode, err, raw)
	}
	return string(got)
}

// Release reviewer, condition 1: a benchmark's request (X-Bench-Run) and a
// normal request to the same script profile get the same defaults: the
// engine receives the same bytes.
func TestScriptBenchAndNormalRequestsGetTheSameDefaults(t *testing.T) {
	c := defaultsCluster(t)
	stream := `{"model":"toy-chat","stream":true,"messages":[{"role":"user","content":"hi"}],"fake_stream_tokens":3}`
	normal, bench := engineBody(t, c, stream, false), engineBody(t, c, stream, true)
	want := `{"stream_options":{"include_usage":true},` + stream[1:]
	if normal != want || bench != want {
		t.Fatalf("the engine received:\n normal    %s\n benchmark %s\nwant both %s", normal, bench, want)
	}
}

// Release reviewer, condition 2: a default never overwrites a key the
// request already sets, for a benchmark's request and a normal one alike.
func TestScriptDefaultsNeverOverwriteARequestKey(t *testing.T) {
	c := defaultsCluster(t)
	for _, body := range []string{
		`{"model":"toy-chat","stream":true,"stream_options":{"include_usage":false},"messages":[],"fake_stream_tokens":3}`,
		`{"model":"toy-chat","stream":true,"stream_options":{"include_usage":true},"messages":[],"fake_stream_tokens":3}`,
	} {
		for _, bench := range []bool{false, true} {
			if got := engineBody(t, c, body, bench); got != body {
				t.Errorf("benchmark %v: the engine received\n %s\nwant as sent\n %s", bench, got, body)
			}
		}
	}
}
