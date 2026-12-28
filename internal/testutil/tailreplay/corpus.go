package tailreplay

import (
	"fmt"
	"strings"
)

// The corpus: responses in the shapes the pinned llama-server sends (the
// objects and key order of tools/server/server-task.cpp, as
// internal/proxy/llamashape_test.go describes them, and the figures of
// live captures and issue #31's benchmark), plus the OpenAI shapes a
// second engine sends (usage only, prompt_tokens_details, the Responses
// API) and the broken ones: errors, truncated streams, events split
// across writes, keep-alive comments before the first token.

const (
	JSON = "application/json"
	SSE  = "text/event-stream"
)

const (
	fp = `"created":1795000000,"id":"chatcmpl-x","model":"m","object":"chat.completion.chunk","system_fingerprint":"b1-a01665d"`

	timingsWarm = `"timings":{"cache_n":76,"predicted_ms":61.2,"predicted_n":8,"predicted_per_second":130.7,"predicted_per_token_ms":7.65,` +
		`"prompt_ms":9.1,"prompt_n":1,"prompt_per_second":109.9,"prompt_per_token_ms":9.1}`
	usageWarm = `"usage":{"completion_tokens":8,"prompt_tokens":77,"prompt_tokens_details":{"cached_tokens":76},"total_tokens":85}`

	// issue #31, prompt p3: 4,530 prompt tokens read in 141.3 s
	timingsLong = `"timings":{"cache_n":0,"predicted_ms":5210.4,"predicted_n":256,"predicted_per_second":49.13,"predicted_per_token_ms":20.35,` +
		`"prompt_ms":141312.7,"prompt_n":4530,"prompt_per_second":32.06,"prompt_per_token_ms":31.19}`
	usageLong = `"usage":{"completion_tokens":256,"prompt_tokens":4530,"prompt_tokens_details":{"cached_tokens":0},"total_tokens":4786}`
)

func chunk(content string) string {
	return `data: {"choices":[{"delta":{"content":"` + content + `"},"finish_reason":null,"index":0}],` + fp + "}\n\n"
}

func chunkTimed(content string, promptN, cacheN, predictedN int) string {
	return `data: {"choices":[{"delta":{"content":"` + content + `"},"finish_reason":null,"index":0}],` + fp +
		fmt.Sprintf(`,"timings":{"cache_n":%d,"predicted_ms":%d,"predicted_n":%d,"predicted_per_second":120.5,"prompt_ms":1116.5,"prompt_n":%d,"prompt_per_second":412.0}}`,
			cacheN, predictedN*8, predictedN, promptN) + "\n\n"
}

func streamEnd(timings string) string {
	return `data: {"choices":[{"delta":{},"finish_reason":"length","index":0}],` + fp + `,` + timings + "}\n\ndata: [DONE]\n\n"
}

func streamUsageEnd(timings, usage string) string {
	return `data: {"choices":[{"delta":{},"finish_reason":"length","index":0}],` + fp + "}\n\n" +
		`data: {"choices":[],` + fp + `,` + timings + `,` + usage + "}\n\ndata: [DONE]\n\n"
}

func progress(cache, processed, timeMS, total int) string {
	return `data: {"choices":[{"delta":{"content":null,"role":"assistant"},"finish_reason":null,"index":0}],` + fp +
		fmt.Sprintf(`,"prompt_progress":{"cache":%d,"processed":%d,"time_ms":%d,"total":%d}}`, cache, processed, timeMS, total) + "\n\n"
}

func tokens(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = chunk(fmt.Sprintf("t%d ", i))
	}
	return out
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func cat(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func chatFinal(fields ...string) string {
	return `{"choices":[{"finish_reason":"length","index":0,"message":{"content":"Suddenly","role":"assistant"}}],` +
		`"created":1795000000,"id":"chatcmpl-x","model":"m","object":"chat.completion","system_fingerprint":"b1-a01665d"` +
		prefixComma(fields) + "}"
}

func prefixComma(fields []string) string {
	if len(fields) == 0 {
		return ""
	}
	return "," + strings.Join(fields, ",")
}

// keepAlive is the comment line llama-server sends about every 30 s while a
// long prompt is read (issue #31).
const keepAlive = ": keep-alive\n\n"

// Corpus is every recorded tail, in a fixed order.
func Corpus() []Tail {
	split := streamUsageEnd(timingsWarm, usageWarm)
	half := len(split) / 2
	return []Tail{
		// non-streamed answers
		{Name: "json chat, usage and timings", ContentType: JSON, Chunks: []string{chatFinal(timingsWarm, usageWarm)}},
		{Name: "json chat, usage and timings, repeat with 28 cached", ContentType: JSON, Chunks: []string{chatFinal(
			`"timings":{"cache_n":28,"predicted_n":160,"prompt_n":4}`,
			`"usage":{"completion_tokens":160,"prompt_tokens":32,"prompt_tokens_details":{"cached_tokens":28},"total_tokens":192}`)}},
		{Name: "json chat, timings only", ContentType: JSON, Chunks: []string{chatFinal(timingsWarm)}},
		{Name: "json chat, timings only, first of a repeat", ContentType: JSON, Chunks: []string{chatFinal(`"timings":{"cache_n":0,"predicted_n":160,"prompt_n":32}`)}},
		{Name: "json chat, usage only (OpenAI shape, cached tokens in details)", ContentType: JSON, Chunks: []string{chatFinal(
			`"usage":{"completion_tokens":12,"prompt_tokens":340,"prompt_tokens_details":{"cached_tokens":256},"total_tokens":352}`)}},
		{Name: "json responses API usage", ContentType: JSON, Chunks: []string{`{"id":"resp_1","object":"response","status":"completed",` +
			`"output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}],` +
			`"usage":{"input_tokens":41,"input_tokens_details":{"cached_tokens":32},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":48}}`}},
		{Name: "json embeddings usage", ContentType: JSON, Chunks: []string{`{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],` +
			`"usage":{"prompt_tokens":2,"total_tokens":2}}`}},
		{Name: "json completions, usage and timings", ContentType: JSON, Chunks: []string{`{"choices":[{"finish_reason":"stop","index":0,"text":"tok0 tok1 "}],` +
			`"object":"text_completion",` + usageWarm + `,` + timingsWarm + `}`}},
		{Name: "json error 500", ContentType: JSON, Status: 500, Chunks: []string{`{"error":{"code":500,"message":"failed to decode","type":"server_error"}}`}},
		{Name: "json error 400, context too long", ContentType: JSON, Status: 400, Chunks: []string{`{"error":{"code":400,"message":"the request exceeds the available context size","n_ctx":4096,"n_prompt_tokens":5000,"type":"exceed_context_size_error"}}`}},
		{Name: "json usage without prompt tokens, timings with cache", ContentType: JSON, Chunks: []string{chatFinal(timingsWarm, `"usage":{"completion_tokens":8,"total_tokens":85}`)}},
		{Name: "json zero rates", ContentType: JSON, Chunks: []string{chatFinal(`"timings":{"cache_n":0,"predicted_ms":0,"predicted_n":0,"predicted_per_second":0,"prompt_ms":0,"prompt_n":0,"prompt_per_second":0}`,
			`"usage":{"completion_tokens":0,"prompt_tokens":0,"total_tokens":0}`)}},
		{Name: "json keys inside a string are not keys", ContentType: JSON, Chunks: []string{`{"choices":[{"index":0,"message":{"role":"assistant",` +
			`"content":"say \"usage\":{\"prompt_tokens\":999} and \"timings\":{\"predicted_per_second\":1}"}}],"object":"chat.completion"}`}},
		{Name: "json split over three writes", ContentType: JSON, Chunks: func() []string {
			b := chatFinal(timingsWarm, usageWarm)
			return []string{b[:40], b[40:200], b[200:]}
		}()},
		{Name: "json truncated", ContentType: JSON, Truncate: true, Chunks: []string{chatFinal(timingsWarm, usageWarm)[:150]}},

		// streams
		{Name: "sse plain, timings on the last event", ContentType: SSE, Chunks: cat(tokens(8), []string{streamEnd(timingsWarm)})},
		{Name: "sse include_usage", ContentType: SSE, Chunks: cat(tokens(8), []string{split})},
		{Name: "sse include_usage, final event split across writes", ContentType: SSE, Chunks: cat(tokens(8), []string{split[:half], split[half:]})},
		{Name: "sse timings_per_token", ContentType: SSE, Chunks: []string{chunkTimed("a", 460, 2000, 1), chunkTimed("b", 460, 2000, 2),
			chunkTimed("c", 460, 2000, 3), streamEnd(`"timings":{"cache_n":2000,"predicted_ms":24,"predicted_n":3,"predicted_per_second":120.5,"prompt_ms":1116.5,"prompt_n":460,"prompt_per_second":412.0}`)}},
		{Name: "sse return_progress", ContentType: SSE, Chunks: cat([]string{progress(2000, 2000, 0, 6000), progress(2000, 4000, 900, 6000), progress(2000, 6000, 1800, 6000)},
			tokens(3), []string{streamEnd(`"timings":{"cache_n":2000,"predicted_ms":30,"predicted_n":3,"predicted_per_second":100,"prompt_ms":1800,"prompt_n":4000,"prompt_per_second":2222.2}`)})},
		{Name: "sse 1 keep-alive before the first token", ContentType: SSE, Chunks: cat([]string{keepAlive}, tokens(4), []string{streamUsageEnd(timingsLong, usageLong)})},
		{Name: "sse 4 keep-alives before the first token", ContentType: SSE, Chunks: cat(repeat(keepAlive, 4), tokens(4), []string{streamUsageEnd(timingsLong, usageLong)})},
		{Name: "sse 19 bare comment keep-alives before the first token", ContentType: SSE, Chunks: cat(repeat(":\n\n", 19), tokens(4), []string{streamEnd(timingsLong)})},
		{Name: "sse keep-alive between tokens", ContentType: SSE, Chunks: cat(tokens(2), []string{keepAlive}, tokens(2), []string{streamEnd(timingsWarm)})},
		{Name: "sse role-only event before the first token", ContentType: SSE, Chunks: cat([]string{
			`data: {"choices":[{"delta":{"content":null,"role":"assistant"},"finish_reason":null,"index":0}],` + fp + "}\n\n"}, tokens(3), []string{streamEnd(timingsWarm)})},
		{Name: "sse reasoning before content", ContentType: SSE, Chunks: cat([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"Let me think"},"finish_reason":null,"index":0}],` + fp + "}\n\n"}, tokens(2), []string{streamEnd(timingsWarm)})},
		{Name: "sse tool call first", ContentType: SSE, Chunks: []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f","arguments":""}}]},"finish_reason":null,"index":0}],` + fp + "}\n\n",
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]},"finish_reason":null,"index":0}],` + fp + "}\n\n",
			streamUsageEnd(timingsWarm, usageWarm)}},
		{Name: "sse completions text", ContentType: SSE, Chunks: []string{
			`data: {"choices":[{"finish_reason":null,"index":0,"text":"tok0 "}],"object":"text_completion"}` + "\n\n",
			`data: {"choices":[{"finish_reason":null,"index":0,"text":"tok1 "}],"object":"text_completion"}` + "\n\n",
			`data: {"choices":[{"finish_reason":"length","index":0,"text":""}],"object":"text_completion",` + timingsWarm + "}\n\ndata: [DONE]\n\n"}},
		{Name: "sse OpenAI shape: role chunk, usage chunk, no timings", ContentType: SSE, Chunks: cat([]string{
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}],"usage":null}` + "\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"Hi"},"logprobs":null,"finish_reason":null}],"usage":null}` + "\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":""},"logprobs":null,"finish_reason":"stop"}],"usage":null}` + "\n\n",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":17,"total_tokens":19,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":16}}}` + "\n\n",
			"data: [DONE]\n\n"})},
		{Name: "sse first token event split across writes", ContentType: SSE, Chunks: func() []string {
			c := chunk("first")
			return cat([]string{keepAlive, c[:30], c[30:]}, tokens(2), []string{streamEnd(timingsWarm)})
		}()},
		{Name: "sse truncated after tokens", ContentType: SSE, Truncate: true, Chunks: tokens(3)},
		{Name: "sse truncated in the middle of an event", ContentType: SSE, Truncate: true, Chunks: cat(tokens(3), []string{streamEnd(timingsWarm)[:120]})},
		{Name: "sse truncated during the prompt", ContentType: SSE, Truncate: true, Chunks: repeat(keepAlive, 2)},
		{Name: "sse error event only", ContentType: SSE, Chunks: []string{`data: {"error":{"code":500,"message":"Input prompt is too big compared to KV size","type":"server_error"}}` + "\n\n"}},
		{Name: "sse error event after tokens", ContentType: SSE, Chunks: cat(tokens(2), []string{`data: {"error":{"code":500,"message":"slot unavailable","type":"server_error"}}` + "\n\n"})},
		{Name: "sse longer than the tail buffer", ContentType: SSE, Chunks: cat(tokens(400), []string{streamUsageEnd(timingsLong, usageLong)})},

		// added after the golden (issue #31's answers without content)
		{Name: "sse refusal only", ContentType: SSE, Chunks: cat([]string{keepAlive,
			`data: {"choices":[{"delta":{"refusal":"I can't help with that."},"finish_reason":null,"index":0}],` + fp + "}\n\n"},
			[]string{streamUsageEnd(timingsWarm, usageWarm)})},
		{Name: "sse empty completion", ContentType: SSE, Chunks: []string{
			`data: {"choices":[{"delta":{"content":null,"role":"assistant"},"finish_reason":null,"index":0}],` + fp + "}\n\n",
			streamEnd(`"timings":{"cache_n":0,"predicted_ms":0,"predicted_n":0,"predicted_per_second":0,"prompt_ms":40.2,"prompt_n":26,"prompt_per_second":646.8}`)}},
		{Name: "sse empty completion after keep-alives", ContentType: SSE, Chunks: cat(repeat(keepAlive, 3), []string{
			streamUsageEnd(`"timings":{"cache_n":0,"predicted_ms":0,"predicted_n":0,"predicted_per_second":0,"prompt_ms":95210.0,"prompt_n":3100,"prompt_per_second":32.56}`,
				`"usage":{"completion_tokens":0,"prompt_tokens":3100,"total_tokens":3100}`)})},
		{Name: "sse error mid-stream after keep-alives", ContentType: SSE, Chunks: cat(repeat(keepAlive, 3), []string{
			`data: {"error":{"code":500,"message":"slot unavailable","type":"server_error"}}` + "\n\n"})},
	}
}
