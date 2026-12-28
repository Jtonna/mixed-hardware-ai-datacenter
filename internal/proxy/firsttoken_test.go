package proxy

import (
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		data string
		want eventKind
	}{
		// generated text, in each recognised shape
		{`{"choices":[{"delta":{"content":"a"}}]}`, eventToken},
		{`{"choices":[{"delta":{"reasoning_content":"hm"}}]}`, eventToken},
		{`{"choices":[{"delta":{"reasoning":"hm"}}]}`, eventToken},
		{`{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`, eventToken},
		{`{"choices":[{"delta":{"function_call":{"name":"f","arguments":""}}}]}`, eventToken},
		{`{"choices":[{"delta":{"refusal":"no"}}]}`, eventToken},
		{`{"choices":[{"delta":{"audio":{"id":"a","data":"UklG"}}}]}`, eventToken},
		{`{"choices":[{"index":0,"text":"tok"}]}`, eventToken},
		{`{"choices":[{"delta":{}},{"delta":{"content":"b"}}]}`, eventToken},
		{`{"type":"response.output_text.delta","delta":"Hi"}`, eventToken},
		{`{"type":"response.function_call_arguments.delta","delta":"{\""}`, eventToken},
		{`{"type":"response.image_generation_call.partial_image","partial_image_b64":"iVBO"}`, eventToken},
		{`{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}`, eventToken},
		{`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"a"}}`, eventToken},
		{`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"so"}}`, eventToken},
		{`{"type":"speech.audio.delta","audio":"UklGR"}`, eventToken},
		{`{"type":"transcript.text.delta","delta":"Hel"}`, eventToken},
		{`{"type":"image_generation.partial_image","b64_json":"iVBO","partial_image_index":0}`, eventToken},
		{`{"type":"image_edit.completed","b64_json":"iVBO"}`, eventToken},
		{`{"type":"some.future.delta","delta":"x"}`, eventToken},
		{`{"content":"tok","stop":false}`, eventToken},
		{`{"content":[{"type":"text","text":"a"}]}`, eventToken},
		{`{"model":"m","message":{"role":"assistant","content":"a"},"done":false}`, eventToken},
		{`{"model":"m","message":{"role":"assistant","content":"","thinking":"hm"},"done":false}`, eventToken},
		{`{"model":"m","response":"a","done":false}`, eventToken},

		// recognised, no generated text
		{`{"choices":[{"delta":{"role":"assistant","content":null}}]}`, eventOther},
		{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`, eventOther},
		{`{"choices":[{"delta":{}}],"prompt_progress":{"total":10,"processed":5}}`, eventOther},
		{`{"choices":[{"delta":{"tool_calls":[]}}]}`, eventOther},
		{`{"choices":[{"delta":{"function_call":null}}]}`, eventOther},
		{`{"choices":[{"text":""}]}`, eventOther},
		{`{"choices":[],"usage":{"prompt_tokens":3}}`, eventOther},
		{`{"error":{"code":500,"message":"x"}}`, eventOther},
		{`{"type":"response.created","response":{"id":"r"}}`, eventOther},
		{`{"type":"response.completed","response":{"id":"r"}}`, eventOther},
		{`{"type":"response.output_text.delta","delta":""}`, eventOther},
		{`{"type":"message_start","message":{"id":"m"}}`, eventOther},
		{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`, eventOther},
		{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, eventOther},
		{`{"type":"content_block_delta","delta":{"type":"text_delta","text":""}}`, eventOther},
		{`{"type":"ping"}`, eventOther},
		{`{"type":"speech.audio.done","usage":{}}`, eventOther},
		{`{"type":"image_generation.partial_image","b64_json":""}`, eventOther},
		{`{"content":""}`, eventOther},
		{`{"content":[{"type":"text","text":""}]}`, eventOther},
		{`{"prompt_progress":{"total":10,"processed":5}}`, eventOther},
		{`{"model":"m","message":{"role":"assistant","content":""},"done":true}`, eventOther},

		// not a shape the rule knows
		{`{"foo":1}`, eventUnknown},
		{`{"type":"something.else"}`, eventUnknown},
		{`one`, eventUnknown},
		{`{"choices":[{"delta":{"content":"a"`, eventUnknown},

		{`[DONE]`, eventNone},
	} {
		if got := classify([]byte(c.data)); got != c.want {
			t.Errorf("%s: %v, want %v", c.data, got, c.want)
		}
	}
}

// feedAll feeds the pieces, then ends the stream, and reports in which
// piece (len(pieces): at the end; -1: never) the token or its stand-in was
// set, and whether it was the stand-in.
func feedAll(pieces ...string) (at int, fromData bool) {
	var s tokenScan
	for i, p := range pieces {
		if r := s.feed([]byte(p)); r.token || r.fromData {
			return i, r.fromData
		}
	}
	if r := s.finish(); r.token || r.fromData {
		return len(pieces), r.fromData
	}
	return -1, false
}

// The scan finds a token event split anywhere across reads, after any
// number of keep-alive comments, and skips a line longer than its bound.
func TestTokenScanAcrossReads(t *testing.T) {
	stream := ": keep-alive\n\n:\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":null}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"next\"}}]}\n\n"
	at := strings.Index(stream, "first") + len(`first"}}]}`) // the token event's line ends right after this
	for _, eol := range []string{"\n", "\r\n", "\r"} {
		st := strings.ReplaceAll(stream, "\n", eol)
		at := at + strings.Count(stream[:at], "\n")*(len(eol)-1)
		for cut := 1; cut < len(st); cut++ {
			got, _ := feedAll(st[:cut], st[cut:])
			want := 0
			if cut <= at {
				want = 1
			}
			if got != want {
				t.Fatalf("line end %q, cut at %d: found in read %d, want %d", eol, cut, got, want)
			}
		}
	}
	var s tokenScan
	long := "data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", maxScanLine) + "\"}}]}\n\n"
	if r := s.feed([]byte(long[:maxScanLine/2])); r.token || r.firstData {
		t.Fatal("a line over the bound was read")
	}
	if r := s.feed([]byte(long[maxScanLine/2:])); r.token || !r.firstData {
		t.Fatalf("a data line over the bound: %+v, want an event of no known shape", r)
	}
	if r := s.feed([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n")); !r.token || len(s.line) != 0 {
		t.Fatal("the next event after a skipped line was missed")
	}
}

// Shapes the line scan used to miss: an event's data over several data
// lines, bare CR line ends, a last line with no line end.
func TestTokenScanEventShapes(t *testing.T) {
	for _, c := range []struct {
		name     string
		pieces   []string
		at       int
		fromData bool
	}{
		{"data over two lines", []string{": ka\n\n", "data: {\"choices\":[{\"delta\":\ndata: {\"content\":\"a\"}}]}\n\n"}, 1, false},
		{"data over two lines, two reads", []string{"data: {\"choices\":[{\"delta\":\n", "data: {\"content\":\"a\"}}]}\n\n"}, 1, false},
		{"bare CR", []string{": ka\r\r", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\r"}, 1, false},
		{"CRLF split between reads", []string{"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r", "\n\r\n"}, 0, false},
		{"last line with no line end", []string{": ka\n\n", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}"}, 2, false},
		{"empty answer", []string{": ka\n\n", "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n", "data: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"}, -1, false},
		{"comments only", []string{": ka\n\n", ":\n\n"}, -1, false},
		{"[DONE] only", []string{"data: [DONE]\n\n"}, -1, false},
		{"unknown shape, at the end", []string{": ka\n\n", "data: {\"foo\":1}\n\n", "data: {\"foo\":2}\n\n"}, 3, true},
		{"unknown shape, then recognised without text", []string{"data: {\"foo\":1}\n\n", "data: {\"error\":{\"code\":500}}\n\n"}, -1, false},
		{"unknown shape, bounded", []string{strings.Repeat("data: {\"foo\":1}\n\n", unrecognisedAfter-1), "data: {\"foo\":1}\n\n", "data: {\"foo\":1}\n\n"}, 1, true},
		{"broken JSON over lines, at the end", []string{"data: {\"a\":\n", "data: \n\n"}, 2, true},
		{"plain text data", []string{"data: hello\n\n", "data: world\n\n"}, 2, true},
	} {
		if at, fromData := feedAll(c.pieces...); at != c.at || fromData != c.fromData {
			t.Errorf("%s: at %d (from data %v), want %d (%v)", c.name, at, fromData, c.at, c.fromData)
		}
	}
}

// The stand-in is the first data event's time, never a comment's, and is
// marked; a recognised token is not marked.
func TestFirstDataStandsIn(t *testing.T) {
	b := &watchBody{sse: true, live: &Live{}}
	b.watchLive([]byte(": keep-alive\n\n"))
	time.Sleep(30 * time.Millisecond)
	before := time.Now()
	b.watchLive([]byte("data: {\"foo\":1}\n\n"))
	after := time.Now()
	time.Sleep(30 * time.Millisecond)
	b.watchLive([]byte("data: {\"foo\":2}\n\n"))
	if !b.live.FirstToken().IsZero() {
		t.Fatal("set before the stream ended")
	}
	b.endScan()
	ft := b.live.FirstToken()
	if ft.Before(before) || ft.After(after) || !b.live.FirstTokenIsFirstData() {
		t.Fatalf("first token %v, want between %v and %v, from data %v", ft, before, after, b.live.FirstTokenIsFirstData())
	}

	b = &watchBody{sse: true, live: &Live{}}
	b.watchLive([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"))
	b.endScan()
	if b.live.FirstToken().IsZero() || b.live.FirstTokenIsFirstData() {
		t.Fatal("a recognised token")
	}
}
