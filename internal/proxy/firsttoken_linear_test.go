package proxy

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// multiLineEvent is the PR #42 review's probe: one data event whose first
// line opens a JSON value that only its last line closes, n lines long.
func multiLineEvent(n int) []byte {
	var b bytes.Buffer
	b.WriteString("data: {\"a\":[\n")
	for i := 0; i < n; i++ {
		b.WriteString("data: 1,\n")
	}
	b.WriteString("data: 1]}\n\n")
	b.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"tok\"}}]}\n\n")
	return b.Bytes()
}

// scanIn4K feeds a stream to a scan in 4 KiB reads, as a network gives it.
func scanIn4K(stream []byte) (token bool) {
	var s tokenScan
	for p := stream; len(p) > 0; {
		n := min(len(p), 4096)
		if r := s.feed(p[:n]); r.token {
			return true
		}
		p = p[n:]
	}
	return s.finish().token
}

// While a long multi-line event is read, its bytes reach the client: the
// forward path never waits for the scanner to finish an event. The
// request is a GET with no body: a passed-through request body can race
// the upstream's early answer and drop the upstream connection (a proxy
// bug of its own, see #50), which this test is not about. An end of the
// stream after the lines arrived is fine; one before is logged with the
// bytes read, and fails.
func TestBytesFlowDuringALongEvent(t *testing.T) {
	const lines = 50000
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"a\":[\n")
		for i := 0; i < lines; i++ {
			io.WriteString(w, "data: 1,\n")
		}
		fl.Flush()
		select { // the event is not finished yet
		case <-release:
		case <-r.Context().Done():
		}
		io.WriteString(w, "data: 1]}\n\ndata: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	defer close(release)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Forward(w, r, Options{Addr: strings.TrimPrefix(up.URL, "http://"), Live: &Live{}})
	}))
	defer front.Close()
	resp, err := http.Get(front.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	type outcome struct {
		n     int
		bytes int64
		err   error
	}
	got := make(chan outcome, 1)
	go func() {
		br := bufio.NewReader(resp.Body)
		var o outcome
		for o.n < lines {
			line, err := br.ReadString('\n')
			o.bytes += int64(len(line))
			if err != nil {
				o.err = err
				break
			}
			if line == "data: 1,\n" {
				o.n++
			}
		}
		got <- o
	}()
	select {
	case o := <-got:
		if o.n != lines {
			t.Logf("the stream ended early: %d bytes, %d of the %d lines, %v", o.bytes, o.n, lines, o.err)
			t.Fatalf("the client got %d of the %d lines sent", o.n, lines)
		}
	case <-time.After(5 * time.Second): // befa50b: about 15 s, the scanner holding each read
		t.Fatal("the client did not get the event's lines within 5 s while the event was unfinished")
	}
}

// FuzzTokenScan: any stream, in any split into reads, never panics, and
// the split does not change the outcome (token, stand-in or none).
func FuzzTokenScan(f *testing.F) {
	for _, seed := range []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
		": keep-alive\n\n:\n\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n",
		"data: {\"a\":\ndata: 1}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n",
		"data: {\"frame\":1}\r\n\r\ndata: {\"frame\":2}\r\rdata: [DONE]\n\n",
		"data: {\"error\":{\"message\":\"x\"}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"cont",
		string(multiLineEvent(50)),
	} {
		f.Add([]byte(seed), uint16(7))
	}
	f.Fuzz(func(t *testing.T, stream []byte, cut uint16) {
		outcome := func(r scanResult) int {
			switch {
			case r.token:
				return 1
			case r.fromData:
				return 2
			}
			return 0
		}
		whole := func() int {
			var s tokenScan
			if o := outcome(s.feed(stream)); o != 0 {
				return o
			}
			return outcome(s.finish())
		}()
		step := int(cut)%64 + 1
		split := func() int {
			var s tokenScan
			for p := stream; len(p) > 0; {
				n := min(len(p), step)
				if o := outcome(s.feed(p[:n])); o != 0 {
					return o
				}
				p = p[n:]
			}
			return outcome(s.finish())
		}()
		if whole != split {
			t.Fatalf("whole stream: %d, in reads of %d: %d", whole, step, split)
		}
	})
}
