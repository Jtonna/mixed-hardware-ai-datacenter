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
	post := func() *http.Request { return httptest.NewRequest("POST", "/x", strings.NewReader("abc")) }
	chunked := post()
	chunked.ContentLength = -1
	empty := httptest.NewRequest("POST", "/x", strings.NewReader(""))
	get := httptest.NewRequest("GET", "/x", nil)
	upload := post()
	upload.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	noBoundary := post()
	noBoundary.Header.Set("Content-Type", "multipart/form-data")
	h2 := post()
	h2.ProtoMajor, h2.ProtoMinor = 2, 0
	for _, c := range []struct {
		name    string
		r       *http.Request
		rawBody bool
		want    bool
	}{
		{"own body on a raw route", post(), true, true},
		{"chunked own body on a raw route", chunked, true, true},
		{"Content-Length 0", empty, true, false},
		{"no body", get, true, false},
		{"JSON on an uploads route (replayed from memory)", post(), false, false},
		{"multipart upload", upload, false, true},
		{"multipart without a boundary", noBoundary, false, false},
		{"HTTP/2", h2, true, false},
	} {
		got := PassesBodyThrough(c.r, c.rawBody)
		w := httptest.NewRecorder()
		marked := markedPassThrough(MarkPassThrough(w, c.r, c.rawBody))
		closes := w.Header().Get("Connection") == "close"
		if got != c.want || marked != got || closes != got {
			t.Errorf("%s: passes %v (want %v), marked %v, Connection: close %v", c.name, got, c.want, marked, closes)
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
		// never reused (as in the api's duplexUpstream): Go 1.25's server,
		// under full duplex with the body left unread, can start a
		// background read in the body's close and then panic at the idle
		// Peek ("invalid concurrent Body.Read call")
		w.Header().Set("Connection", "close")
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
	f := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res <- Forward(w, MarkPassThrough(w, r, true), Options{Addr: upstreamAddr(up)})
	}))
	defer f.Close()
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
	select {
	case r := <-res:
		if r.Reason() != "" || r.Aborted || r.DuplexErr != nil {
			t.Fatalf("%+v reason %q", r, r.Reason())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Forward did not return within 5 s of the answer's end")
	}
}

// infoRecorder is a recorder that, like a server, passes a 1xx on (counts
// it) and keeps waiting for the final answer; httptest's own takes a 1xx
// for the final status.
type infoRecorder struct {
	*httptest.ResponseRecorder
	infos int
}

func (r *infoRecorder) WriteHeader(code int) {
	if code < 200 {
		r.infos++
		return
	}
	r.ResponseRecorder.WriteHeader(code)
}

// An upstream 1xx makes httputil.ReverseProxy clear the whole response
// header map (Got1xxResponse): the final answer to a pass-through request
// must still say Connection: close, a 200 and a 502 after the 1xx alike,
// and the answer of a request whose body is not passed through must not.
func TestForwardConnectionCloseSurvivesA1xx(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.WriteHeader(http.StatusEarlyHints)
		if r.URL.Path == "/fail" { // the 1xx is written at once; a Flush would add a 200
			panic(http.ErrAbortHandler) // dropped: the proxy answers 502
		}
		io.WriteString(w, "ok")
	}))
	defer up.Close()
	addr := strings.TrimPrefix(up.URL, "http://")
	for _, c := range []struct {
		name, path string
		rawBody    bool
		o          Options
		status     int
		close      bool
	}{
		{"own body, 200", "/ok", true, Options{}, 200, true},
		{"own body, 502", "/fail", true, Options{}, http.StatusBadGateway, true},
		{"JSON replayed from memory", "/ok", false, Options{Body: io.NopCloser(strings.NewReader("{}")), BodyLen: 2}, 200, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := &infoRecorder{ResponseRecorder: httptest.NewRecorder()}
			r := MarkPassThrough(w, httptest.NewRequest("POST", c.path, strings.NewReader("abc")), c.rawBody)
			o := c.o
			o.Addr = addr
			Forward(w, r, o)
			if w.infos != 1 || w.Code != c.status {
				t.Fatalf("%d 1xx, status %d, want 1 and %d", w.infos, w.Code, c.status)
			}
			if got := w.Result().Header.Get("Connection") == "close"; got != c.close {
				t.Errorf("Connection: close on the final answer %v, want %v", got, c.close)
			}
		})
	}
}
