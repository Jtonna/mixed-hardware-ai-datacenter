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

// The scanner's time is linear in the stream: four times the lines takes at most about four times as
// long. The bound is 8 (quadratic work gives 16), on the fastest of five
// runs of each size, so load on the machine does not decide it. Before the
// fix: 1,000 lines 7 ms, 10,000 lines 0.67 s, 40,000 lines 12.1 s (review).
func TestTokenScanLinearTime(t *testing.T) {
	fastest := func(n int) time.Duration {
		stream := multiLineEvent(n)
		best, spent := time.Duration(1<<62), time.Duration(0)
		for i := 0; i < 5 && spent < 2*time.Second; i++ { // one slow run is enough to judge
			t0 := time.Now()
			if !scanIn4K(stream) {
				t.Fatalf("%d lines: no token", n)
			}
			d := time.Since(t0)
			best, spent = min(best, d), spent+d
		}
		return best
	}
	small, large := fastest(20000), fastest(80000)
	t.Logf("20,000 lines: %v; 80,000 lines: %v (ratio %.1f)", small, large, float64(large)/float64(small))
	if large > 8*small+5*time.Millisecond {
		t.Errorf("80,000 lines took %v, 20,000 took %v: not linear", large, small)
	}
}

// While a long multi-line event is read, its bytes reach the client: the
// forward path never waits for the scanner to finish an event.
func TestBytesFlowDuringALongEvent(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "data: {\"a\":[\n")
		for i := 0; i < 50000; i++ {
			io.WriteString(w, "data: 1,\n")
		}
		fl.Flush()
		<-release // the event is not finished yet
		io.WriteString(w, "data: 1]}\n\ndata: [DONE]\n\n")
		fl.Flush()
	}))
	defer up.Close()
	defer close(release)
	res := make(chan Result, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res <- Forward(w, r, Options{Addr: strings.TrimPrefix(up.URL, "http://"), Live: &Live{}})
	}))
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make(chan int, 1)
	go func() {
		br := bufio.NewReader(resp.Body)
		n := 0
		for n < 50000 {
			line, err := br.ReadString('\n')
			if err != nil {
				break
			}
			if line == "data: 1,\n" {
				n++
			}
		}
		got <- n
	}()
	select {
	case n := <-got:
		if n != 50000 {
			t.Fatalf("the client got %d of the 50,000 lines sent", n)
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
