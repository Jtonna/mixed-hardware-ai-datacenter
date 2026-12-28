package proxy

import (
	"strings"
	"testing"
)

func TestTokenEvent(t *testing.T) {
	for _, c := range []struct {
		line string
		want bool
	}{
		{`data: {"choices":[{"delta":{"content":"a"}}]}`, true},
		{`data:{"choices":[{"delta":{"content":"a"}}]}`, true},
		{`data: {"choices":[{"delta":{"reasoning_content":"hm"}}]}`, true},
		{`data: {"choices":[{"delta":{"reasoning":"hm"}}]}`, true},
		{`data: {"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, true},
		{`data: {"choices":[{"delta":{"refusal":"no"}}]}`, true},
		{`data: {"choices":[{"index":0,"text":"tok"}]}`, true},
		{`data: {"choices":[{"delta":{}},{"delta":{"content":"b"}}]}`, true},
		{`data: {"type":"response.output_text.delta","delta":"Hi"}`, true},
		{`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}`, true},
		{`data: {"content":"tok","stop":false}`, true},
		{"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r", true},

		{`: keep-alive`, false},
		{`:`, false},
		{``, false},
		{`event: ping`, false},
		{`id: 7`, false},
		{`data: [DONE]`, false},
		{`data: one`, false},
		{`data: {"choices":[{"delta":{"role":"assistant","content":null}}]}`, false},
		{`data: {"choices":[{"delta":{"role":"assistant","content":""}}]}`, false},
		{`data: {"choices":[{"delta":{}}],"prompt_progress":{"total":10,"processed":5}}`, false},
		{`data: {"choices":[{"delta":{"tool_calls":[]}}]}`, false},
		{`data: {"choices":[{"text":""}]}`, false},
		{`data: {"choices":[],"usage":{"prompt_tokens":3}}`, false},
		{`data: {"error":{"code":500,"message":"x"}}`, false},
		{`data: {"type":"response.created","response":{"id":"r"}}`, false},
		{`data: {"choices":[{"delta":{"content":"a"`, false},
	} {
		if got := tokenEvent([]byte(c.line)); got != c.want {
			t.Errorf("%q: %v, want %v", c.line, got, c.want)
		}
	}
}

// The scan finds a token event split anywhere across reads, after any
// number of keep-alive comments, and skips a line longer than its bound.
func TestTokenScanAcrossReads(t *testing.T) {
	stream := ": keep-alive\n\n:\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":null}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"next\"}}]}\n\n"
	at := strings.Index(stream, "first") + len(`first"}}]}`) // the token event's line ends right after this
	for cut := 1; cut < len(stream); cut++ {
		var s tokenScan
		found := -1
		for i, p := range []string{stream[:cut], stream[cut:]} {
			if s.feed([]byte(p)) {
				found = i
				break
			}
		}
		want := 0
		if cut <= at {
			want = 1
		}
		if found != want {
			t.Fatalf("cut at %d: found in read %d, want %d", cut, found, want)
		}
	}
	var s tokenScan
	long := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", maxScanLine) + "\"}}]}\n\n"
	if s.feed([]byte(long[:maxScanLine/2])) || s.feed([]byte(long[maxScanLine/2:])) {
		t.Fatal("a line over the bound was read")
	}
	if !s.feed([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n")) || len(s.line) != 0 {
		t.Fatal("the next event after a skipped line was missed")
	}
}
