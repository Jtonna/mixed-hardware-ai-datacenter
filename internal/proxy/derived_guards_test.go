package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// No rate is derived for a JSON answer, even one sent slowly in pieces
// (its first byte and its end are not a token's times), nor for a stream
// that failed (an error status) or broke off (aborted), even when it
// carried counts (first review, mutations M4 and M9 survived).
func TestForwardDerivesNothingForJSONOrFailedStreams(t *testing.T) {
	const n, gap = 21, 20 * time.Millisecond
	tokens := func(w io.Writer, fl http.Flusher) {
		for i := 0; i < n; i++ {
			if i > 0 {
				time.Sleep(gap)
			}
			io.WriteString(w, "data: "+tokenEvent+"\n\n")
			fl.Flush()
		}
		io.WriteString(w, "data: "+usageTail(1000, 0, n)+"\n\n")
		fl.Flush()
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		check   func(t *testing.T, r Result)
	}{
		{"a JSON answer, 300 ms late, sent in pieces", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			fl := w.(http.Flusher)
			time.Sleep(300 * time.Millisecond) // a prefill span over its floor
			body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"aaaaaaaaaaaaaaaaaaaaa"}}],` +
				`"usage":{"prompt_tokens":1000,"completion_tokens":21,"prompt_tokens_details":{"cached_tokens":0}}}`
			for i := 0; i < len(body); i += 8 {
				io.WriteString(w, body[i:min(i+8, len(body))])
				fl.Flush()
				time.Sleep(gap)
			}
		}, func(t *testing.T, r Result) {
			if r.Stream || r.OutputTokens != n {
				t.Fatalf("the JSON answer was not read: %+v", r)
			}
		}},
		{"a stream with status 500", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(500)
			tokens(w, w.(http.Flusher))
		}, func(t *testing.T, r Result) {
			if r.Status != 500 {
				t.Fatalf("status %d", r.Status)
			}
		}},
		{"a stream that breaks off after its counts", func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", strconv.Itoa(1<<20)) // promised, never sent: the connection drops
			tokens(w, w.(http.Flusher))
		}, func(t *testing.T, r Result) {
			if r.Reason() == "" {
				t.Fatalf("a broken stream had no failure reason: %+v", r)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := httptest.NewServer(c.handler)
			defer up.Close()
			r := forwardDerived(t, up, true)
			c.check(t, r)
			if r.Derived != (DerivedRates{}) || r.TokensPerSecond > 0 || r.PromptPerSecond > 0 {
				t.Errorf("rates derived: %+v", r)
			}
		})
	}
}
