// Package tailreplay replays recorded model-server responses through the
// proxy (proxy.Forward) one chunk at a time and records what the request
// log would get from them: every field of proxy.Result, and the live
// figures (first token, streamed events, prompt progress) after each
// chunk. The proxy goldens and the usage-mapping differentials use it.
//
// The replay is in lockstep: the model server writes one chunk and waits
// until the client has read all of it from the proxy, so every chunk is a
// separate step whatever the network does, and the live figures after a
// chunk are those of exactly the bytes sent so far.
package tailreplay

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
)

// Tail is one recorded response.
type Tail struct {
	Name        string
	ContentType string // "text/event-stream" or "application/json"
	Status      int    // 0: 200
	Chunks      []string
	// Truncate: the model server drops the connection after the last
	// chunk, with no clean end.
	Truncate bool
}

// SSE reports whether the tail is an event stream.
func (t Tail) SSE() bool { return strings.HasPrefix(t.ContentType, "text/event-stream") }

// Record is what one replay gave, in a form that compares and stores as
// JSON (the goldens).
type Record struct {
	Name string `json:"name"`
	// Body is the request body the model server received.
	Body string `json:"body"`

	Status          int     `json:"status"`
	InputTokens     int     `json:"input_tokens"`
	OutputTokens    int     `json:"output_tokens"`
	TokensPerSecond float64 `json:"tokens_per_second"`
	CachedTokens    int     `json:"cached_tokens"`
	PromptMS        float64 `json:"prompt_ms"`
	PredictedMS     float64 `json:"predicted_ms"`
	PromptPerSecond float64 `json:"prompt_per_second"`
	Stream          bool    `json:"stream"`
	Stalled         bool    `json:"stalled"`
	Aborted         bool    `json:"aborted"`
	Cut             bool    `json:"cut"`
	Unloaded        bool    `json:"unloaded"`
	ClientLeft      bool    `json:"client_left"`
	Err             bool    `json:"err"`
	Reason          string  `json:"reason"`

	// FirstTokenAtChunk is the chunk after which the request log's first
	// token time was set (-1: never).
	FirstTokenAtChunk int `json:"first_token_at_chunk"`
	// FirstTokenAtEnd: the first token time was set only when the stream
	// ended (a last line with no line end, or the stand-in of a stream of
	// no recognised shape). FirstData: it is the first data event's time,
	// not a recognised token's (proxy.Live.FirstTokenIsFirstData).
	FirstTokenAtEnd bool `json:"first_token_at_end,omitempty"`
	FirstData       bool `json:"first_data,omitempty"`
	// Events and Prefill are the live figures after each chunk: streamed
	// events counted, and the prompt as the stream said it
	// ("total/reused/processed/tps" or "-" before it is known).
	Events  []int64  `json:"events"`
	Prefill []string `json:"prefill"`
}

// Replay sends request (a JSON body) through proxy.Forward with opts (Addr
// and Live are filled in) to a model server that answers tail, and
// records the outcome.
func Replay(t testing.TB, tail Tail, request string, opts proxy.Options) Record {
	t.Helper()
	next := make(chan struct{})
	gotBody := make(chan string, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody <- string(b)
		w.Header().Set("Content-Type", tail.ContentType)
		// No connection outlives its replay: the proxy's transport is shared
		// by every replay, and a pooled connection to a server already
		// closed, whose port a later replay's server got, would cross them.
		w.Header().Set("Connection", "close")
		if tail.Status != 0 {
			w.WriteHeader(tail.Status)
		}
		for _, c := range tail.Chunks {
			io.WriteString(w, c)
			w.(http.Flusher).Flush()
			select {
			case <-next:
			case <-time.After(10 * time.Second):
				return
			}
		}
		if tail.Truncate {
			panic(http.ErrAbortHandler)
		}
	}))
	defer up.Close()

	live := &proxy.Live{}
	opts.Addr, opts.Live = strings.TrimPrefix(up.URL, "http://"), live
	res := make(chan proxy.Result, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := proxy.Forward(w, r, opts)
		res <- got
		if got.Aborted {
			panic(http.ErrAbortHandler)
		}
	}))
	defer front.Close()

	req, err := http.NewRequest("POST", front.URL+"/v1/chat/completions", strings.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Close = true // the same for the client's own connection
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s: %v", tail.Name, err)
	}
	defer resp.Body.Close()
	rec := Record{Name: tail.Name, FirstTokenAtChunk: -1}
	for i, c := range tail.Chunks {
		buf := make([]byte, len(c))
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			t.Fatalf("%s: chunk %d: %v", tail.Name, i, err)
		}
		if !bytes.Equal(buf, []byte(c)) {
			t.Fatalf("%s: chunk %d reached the client as %q", tail.Name, i, buf)
		}
		if rec.FirstTokenAtChunk < 0 && !FirstToken(live).IsZero() {
			rec.FirstTokenAtChunk = i
		}
		rec.Events = append(rec.Events, live.Chunks())
		rec.Prefill = append(rec.Prefill, prefillOf(live))
		next <- struct{}{}
	}
	io.Copy(io.Discard, resp.Body)
	var r proxy.Result
	select {
	case r = <-res:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: Forward did not return", tail.Name)
	}
	rec.Body = <-gotBody
	rec.FirstTokenAtEnd = rec.FirstTokenAtChunk < 0 && !FirstToken(live).IsZero()
	rec.FirstData = live.FirstTokenIsFirstData()
	rec.Status, rec.InputTokens, rec.OutputTokens, rec.TokensPerSecond = r.Status, r.InputTokens, r.OutputTokens, r.TokensPerSecond
	rec.CachedTokens, rec.PromptMS, rec.PredictedMS, rec.PromptPerSecond = r.CachedTokens, r.PromptMS, r.PredictedMS, r.PromptPerSecond
	rec.Stream, rec.Stalled, rec.Aborted, rec.Cut, rec.Unloaded = r.Stream, r.Stalled, r.Aborted, r.Cut, r.Unloaded
	rec.ClientLeft, rec.Err, rec.Reason = r.ClientLeft, r.Err != nil, r.Reason()
	return rec
}

// FirstToken is the request log's first token time as the proxy reports it.
func FirstToken(l *proxy.Live) time.Time { return l.FirstToken() }

func prefillOf(l *proxy.Live) string {
	total, reused, done, tps, ok := l.Prefill()
	if !ok {
		return "-"
	}
	return fmt.Sprintf("%d/%d/%d/%g", total, reused, done, tps)
}
