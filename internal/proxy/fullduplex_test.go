package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type duplexWriter struct {
	http.ResponseWriter
	on bool
}

func (d *duplexWriter) EnableFullDuplex() error { d.on = true; return nil }

// Forward asks for full duplex through its own statusWriter: the
// controller must reach the server's writer through it.
func TestFullDuplexReachesThroughTheStatusWriter(t *testing.T) {
	inner := &duplexWriter{ResponseWriter: httptest.NewRecorder()}
	if err := fullDuplex(&statusWriter{ResponseWriter: inner}); err != nil || !inner.on {
		t.Fatalf("err %v, reached %v", err, inner.on)
	}
	// a writer that cannot: ErrNotSupported, which Forward reports and goes on
	if err := fullDuplex(&statusWriter{ResponseWriter: httptest.NewRecorder()}); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("err %v", err)
	}
}

func TestPassesBodyThrough(t *testing.T) {
	post := httptest.NewRequest("POST", "/x", strings.NewReader("abc"))
	get := httptest.NewRequest("GET", "/x", nil)
	chunked := httptest.NewRequest("POST", "/x", strings.NewReader("abc"))
	chunked.ContentLength = -1
	replay := io.NopCloser(strings.NewReader("{}"))
	for _, c := range []struct {
		name string
		r    *http.Request
		o    Options
		want bool
	}{
		{"own body", post, Options{}, true},
		{"chunked own body", chunked, Options{}, true},
		{"no body", get, Options{}, false},
		{"JSON replayed from memory", post, Options{Body: replay}, false},
		{"multipart past its prefix", post, Options{Body: replay, PassThrough: true}, true},
	} {
		if got := passesBodyThrough(c.r, c.o); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Issue #50 at Forward itself: the client holds the rest of its body back
// until the answer's first event has reached it; the upstream answers at
// once and never reads the body. Without full duplex the server reads the
// rest (under 256 KiB) before it sends a byte of the answer, which never
// comes, and the test fails at its guard every time; with it the whole
// stream arrives and Forward reports a clean end. See the api tests
// (fullduplex_test.go) for why a large body cannot make this certain.
func TestForwardBodyStillArrivingWhenTheAnswerStarts(t *testing.T) {
	const events = 50
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Go's own server would read the unread body at the first flush, as
		// the proxy's did: this upstream, like a model server, does not
		http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < events; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\n\n", i)
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	res := make(chan Result, 1)
	f := front(t, Options{Addr: upstreamAddr(up)}, res)
	c, err := net.Dial("tcp", strings.TrimPrefix(f.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body := strings.Repeat("x", 129<<10)
	fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body[:1<<10])
	c.SetDeadline(time.Now().Add(5 * time.Second)) // a guard, not what the test waits on
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer while the rest of the body was held back (#50): %v", err)
	}
	rd := bufio.NewReader(resp.Body)
	if _, err := rd.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, body[1<<10:]); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(rd)
	if err != nil {
		t.Fatalf("the stream broke: %v", err)
	}
	if n := strings.Count(string(rest), "data: "); n != events || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
		t.Fatalf("%d more events, ending %q", n, rest[max(0, len(rest)-20):])
	}
	if r := <-res; r.Reason() != "" || r.Aborted || r.DuplexErr != nil {
		t.Fatalf("%+v reason %q", r, r.Reason())
	}
}

// Closing a passed-through body before its end ends a read still waiting
// on the client (the read deadline); a body read to its end is closed with
// deadlines untouched, so its connection can be reused.
func TestPassBodyInterruptsOnlyAnUnfinishedBody(t *testing.T) {
	for _, readAll := range []bool{false, true} {
		interrupted := 0
		b := &passBody{rc: io.NopCloser(strings.NewReader("abc")), interrupt: func() { interrupted++ }}
		if readAll {
			io.ReadAll(b)
		}
		b.Close()
		b.Close()
		if want := map[bool]int{false: 1, true: 0}[readAll]; interrupted != want {
			t.Errorf("read to the end %v: interrupted %d times, want %d", readAll, interrupted, want)
		}
	}
}
