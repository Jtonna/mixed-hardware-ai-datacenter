package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Decode's interval ends at the read of the last generated token: keep-
// alives and a late usage event after it are not decode time (first
// review: 1 s of trailing keep-alives took 50 tok/s to 24.7).
func TestForwardDerivedDecodeEndsAtLastToken(t *testing.T) {
	const gap, n = 20 * time.Millisecond, 51
	for _, tail := range []struct {
		name string
		gap  func(w io.Writer, fl http.Flusher)
	}{
		{"keep-alives", func(w io.Writer, fl http.Flusher) {
			for i := 0; i < 10; i++ {
				time.Sleep(100 * time.Millisecond)
				io.WriteString(w, ": keep-alive\n\n")
				fl.Flush()
			}
		}},
		{"a late usage event", func(w io.Writer, fl http.Flusher) { time.Sleep(time.Second) }},
		// no role chunk before the tokens (second look): an event of no
		// recognised shape after them is not a token either
		{"no role chunk, then a usage event with no choices", func(w io.Writer, fl http.Flusher) {
			time.Sleep(time.Second)
			io.WriteString(w, `data: {"usage":{"prompt_tokens":1000,"completion_tokens":51}}`+"\n\n")
			fl.Flush()
		}},
		{"a finish event, then keep-alives", func(w io.Writer, fl http.Flusher) {
			io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			fl.Flush()
			for i := 0; i < 10; i++ {
				time.Sleep(100 * time.Millisecond)
				io.WriteString(w, ":\n\n")
				fl.Flush()
			}
		}},
	} {
		t.Run(tail.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				fl := w.(http.Flusher)
				for i := 0; i < n; i++ {
					if i > 0 {
						time.Sleep(gap)
					}
					io.WriteString(w, "data: "+tokenEvent+"\n\n")
					fl.Flush()
				}
				tail.gap(w, fl)
				io.WriteString(w, "data: "+usageTail(1000, 0, n)+"\n\ndata: [DONE]\n\n")
				fl.Flush()
			}))
			defer up.Close()
			r := forwardDerived(t, up, true)
			// 50 tokens after the first over at least 1 s of sleeps: at most
			// 50 tok/s; ending at the stream's end gives about 25.
			if !r.Derived.Decode || r.TokensPerSecond < 35 || r.TokensPerSecond > 50.5 {
				t.Fatalf("decode %.1f tok/s (derived %v), want about 50: the tail after the last token counted", r.TokensPerSecond, r.Derived.Decode)
			}
		})
	}
}

// The scan that reports every token: each token event's read is the last
// so far; a usage, finish or comment event is not; in a stream of no
// recognised shape every data event is.
func TestTokenScanEveryReportsLastToken(t *testing.T) {
	s := tokenScan{every: true}
	steps := []struct {
		in          string
		token, last bool
	}{
		{": keep-alive\n\n", false, false},
		{`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n", false, false},
		{"data: " + tokenEvent + "\n\n", true, true},
		{"data: " + tokenEvent + "\n\ndata: " + tokenEvent + "\n\n", false, true},
		{"data: " + tokenEvent[:10], false, false},
		{tokenEvent[10:] + "\n\n", false, true},
		{"data: " + usageTail(5, 0, 4) + "\n\n", false, false},
		{": keep-alive\n\ndata: [DONE]\n\n", false, false},
	}
	for i, st := range steps {
		r := s.feed([]byte(st.in))
		if r.token != st.token || r.last != st.last {
			t.Errorf("step %d %q: token %v last %v, want %v %v", i, st.in, r.token, r.last, st.token, st.last)
		}
	}
	if r := s.finish(); r.token || r.fromData || r.last {
		t.Errorf("finish after tokens: %+v", r)
	}

	u := tokenScan{every: true}
	var from, last int
	for i := 0; i < unrecognisedAfter+3; i++ {
		r := u.feed([]byte("data: " + unknownEvent + "\n\n"))
		if r.fromData {
			from++
		}
		if r.last {
			last++
		}
	}
	if from != 1 || last != unrecognisedAfter+3 {
		t.Errorf("no recognised shape: stand-in %d times, last on %d of %d events", from, last, unrecognisedAfter+3)
	}

	// No role chunk: after a real token an unrecognised event is not last.
	v := tokenScan{every: true}
	if r := v.feed([]byte("data: " + tokenEvent + "\n\n")); !r.last {
		t.Errorf("first token not last: %+v", r)
	}
	if r := v.feed([]byte("data: " + unknownEvent + "\n\n")); r.last {
		t.Errorf("an unrecognised event after a token counted as the last token")
	}

	// Without every (kind llama), the scan stops at the first token.
	p := tokenScan{}
	if r := p.feed([]byte("data: " + tokenEvent + "\n\n")); !r.token || r.last || !p.done {
		t.Errorf("first-token scan: %+v done %v", r, p.done)
	}
}
