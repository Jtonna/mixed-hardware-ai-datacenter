package bench

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A profile's request_defaults can ask the engine for a final usage event
// ("choices": [], stream_options.include_usage), and a benchmark's request
// gets them too. The benchmark's stream reader skips that event: it is not
// a token and not the first token, the text, chunk count and TTFT are
// those of the same stream without it, and it only adds the counts.
func TestChatStreamWithAFinalUsageEvent(t *testing.T) {
	const tokens = `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"a"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"b"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}` + "\n\n"
	serve := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			time.Sleep(100 * time.Millisecond) // the TTFT both streams share
			io.WriteString(w, body)
			fl.Flush()
		}))
	}
	chat := func(body string) (*ChatResponse, []ChatProgress) {
		srv := serve(body)
		defer srv.Close()
		var prog []ChatProgress
		res, err := (&HTTPAPI{Base: srv.URL}).Chat(context.Background(), "run-1",
			ChatRequest{Model: "m", Body: []byte(`{"model":"m","stream":true}`), Stream: true},
			func(p ChatProgress) { prog = append(prog, p) })
		if err != nil {
			t.Fatal(err)
		}
		return res, prog
	}
	plain, plainProg := chat(tokens + "data: [DONE]\n\n")
	with, withProg := chat(tokens + usage + "data: [DONE]\n\n")
	if with.Text != "ab" || with.Text != plain.Text || with.FinishReason != "stop" || plain.FinishReason != "stop" {
		t.Fatalf("text %q / %q, finish %q / %q", with.Text, plain.Text, with.FinishReason, plain.FinishReason)
	}
	if len(withProg) == 0 || len(plainProg) == 0 || withProg[len(withProg)-1].Tokens != 2 || plainProg[len(plainProg)-1].Tokens != 2 {
		t.Fatalf("tokens counted: %+v with the usage event, %+v without", withProg, plainProg)
	}
	if with.TTFTMS == nil || plain.TTFTMS == nil || *with.TTFTMS < 100 || *with.TTFTMS-*plain.TTFTMS > 50 {
		t.Fatalf("TTFT %v with the usage event, %v without", with.TTFTMS, plain.TTFTMS)
	}
	if with.CompletionTokens != 2 || with.PromptTokens != 12 || plain.CompletionTokens != 0 {
		t.Errorf("counts: %d/%d with, %d without", with.PromptTokens, with.CompletionTokens, plain.CompletionTokens)
	}
}
