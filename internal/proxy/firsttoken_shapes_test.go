package proxy_test

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/tailreplay"
)

// Recorded streams of shapes other than llama-server's, through
// proxy.Forward chunk by chunk: where the request log's first token is
// set, and whether it is a recognised token or the first data event
// standing in for one.
func TestFirstTokenRecordedShapes(t *testing.T) {
	const ka = ": keep-alive\n\n"
	ev := func(data string) string { return "data: " + data + "\n\n" }
	for _, c := range []struct {
		tail     tailreplay.Tail
		at       int  // chunk after which it was set (-1: during none)
		atEnd    bool // set when the stream ended
		fromData bool
	}{
		{tail: tailreplay.Tail{Name: "legacy function_call delta", Chunks: []string{ka,
			ev(`{"choices":[{"delta":{"role":"assistant","content":null}}]}`),
			ev(`{"choices":[{"delta":{"function_call":{"name":"get_weather","arguments":""}}}]}`),
			ev(`{"choices":[{"delta":{"function_call":{"arguments":"{}"}}}]}`) + ev(`[DONE]`)}}, at: 2},
		{tail: tailreplay.Tail{Name: "chat audio delta", Chunks: []string{ka,
			ev(`{"choices":[{"delta":{"role":"assistant"}}]}`),
			ev(`{"choices":[{"delta":{"audio":{"id":"audio_1","data":"UklGRiQAAABXQVZF","transcript":"Hi"}}}]}`), ev(`[DONE]`)}}, at: 2},
		{tail: tailreplay.Tail{Name: "speech audio", Chunks: []string{ka,
			ev(`{"type":"speech.audio.delta","audio":"UklGRiQAAABXQVZF"}`),
			ev(`{"type":"speech.audio.done","usage":{"input_tokens":4,"output_tokens":9}}`)}}, at: 1},
		{tail: tailreplay.Tail{Name: "image partial images", Chunks: []string{ka, ka,
			ev(`{"type":"image_generation.partial_image","b64_json":"iVBORw0KGgo","partial_image_index":0}`),
			ev(`{"type":"image_generation.completed","b64_json":"iVBORw0KGgo","usage":{}}`)}}, at: 2},
		{tail: tailreplay.Tail{Name: "Responses API partial image", Chunks: []string{
			ev(`{"type":"response.created","response":{"id":"r"}}`),
			ev(`{"type":"response.image_generation_call.partial_image","partial_image_b64":"iVBO"}`)}}, at: 1},
		{tail: tailreplay.Tail{Name: "Anthropic messages", Chunks: []string{
			"event: message_start\n" + ev(`{"type":"message_start","message":{"id":"m"}}`),
			"event: content_block_start\n" + ev(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
			"event: ping\n" + ev(`{"type":"ping"}`),
			"event: content_block_delta\n" + ev(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`)}}, at: 3},
		{tail: tailreplay.Tail{Name: "Anthropic empty answer", Chunks: []string{
			ev(`{"type":"message_start","message":{"id":"m"}}`),
			ev(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`),
			ev(`{"type":"message_stop"}`)}}, at: -1},
		{tail: tailreplay.Tail{Name: "Ollama chat shape", Chunks: []string{ka,
			ev(`{"model":"m","message":{"role":"assistant","content":"Hi"},"done":false}`),
			ev(`{"model":"m","message":{"role":"assistant","content":""},"done":true}`)}}, at: 1},
		{tail: tailreplay.Tail{Name: "event data over two lines", Chunks: []string{ka,
			"data: {\"choices\":[{\"delta\":\n",
			"data: {\"content\":\"Hi\"}}]}\n\n"}}, at: 2},
		{tail: tailreplay.Tail{Name: "bare CR line ends", Chunks: []string{": keep-alive\r\r",
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\r\r"}}, at: 1},
		{tail: tailreplay.Tail{Name: "last line with no line end", Chunks: []string{ka,
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}"}}, at: -1, atEnd: true},
		{tail: tailreplay.Tail{Name: "unrecognised shape, ends", Chunks: []string{ka, ka,
			ev(`{"tok":"a","seq":1}`), ev(`{"tok":"b","seq":2}`), ev(`{"end":true}`)}}, at: -1, atEnd: true, fromData: true},
		{tail: tailreplay.Tail{Name: "unrecognised shape, cut", Truncate: true, Chunks: []string{ka,
			ev(`{"tok":"a"}`), ev(`{"tok":"b"}`)}}, at: -1, atEnd: true, fromData: true},
		{tail: tailreplay.Tail{Name: "unrecognised shape, long", Chunks: append([]string{ka},
			strings.Split(strings.Repeat(ev(`{"tok":"a"}`)+"|", 12), "|")[:12]...)}, at: 8, fromData: true},
		{tail: tailreplay.Tail{Name: "keep-alives only, cut", Truncate: true, Chunks: []string{ka, ka}}, at: -1},
	} {
		c.tail.ContentType = "text/event-stream"
		r := tailreplay.Replay(t, c.tail, `{"model":"m","stream":true}`, proxy.Options{})
		if r.FirstTokenAtChunk != c.at || r.FirstTokenAtEnd != c.atEnd || r.FirstData != c.fromData {
			t.Errorf("%s: first token at chunk %d, at end %v, first data %v; want %d, %v, %v",
				c.tail.Name, r.FirstTokenAtChunk, r.FirstTokenAtEnd, r.FirstData, c.at, c.atEnd, c.fromData)
		}
	}
}
