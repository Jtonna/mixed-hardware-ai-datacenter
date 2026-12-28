package api

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Issue #50: a body passed through to the upstream as it arrives must
// survive the answer starting before the body has all been read.
//
// The tests make that order certain instead of hoping for it under load:
// the client sends only the start of its body and holds the rest back until
// the first event of the answer has reached it, and the upstream answers a
// long stream at once and never reads the body. Without full duplex Go's
// server, at the proxy's first write, reads the unread rest itself (it is
// under 256 KiB) before it sends a byte of the answer; that rest only comes
// after the answer, so no answer ever comes: the test fails at its guard,
// every time. With full duplex the answer streams, the rest of the body
// goes on to the upstream behind it, and the stream ends cleanly.
//
// A large body cannot make the same order certain: above 256 KiB unread
// the server does not read it but marks the connection to close, and how
// much of a body the socket buffers hold first is up to the kernel.

const duplexEvents = 50

// duplexUpstream answers every request under test at once with a stream
// of duplexEvents events and "[DONE]", without reading the body.
func duplexUpstream(t *testing.T) *env {
	return newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notUnderTest(w, r) {
			return
		}
		// Go's own server would read the unread body at the first flush, as
		// the proxy's did: this upstream, like a model server, does not
		http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < duplexEvents; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\n\n", i)
			w.(http.Flusher).Flush()
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
}

// heldBack sends a POST of head+rest with the rest held back until the
// first event of the answer has arrived (not at all when sendRest is
// false), then reads the whole answer. It returns the events read.
func heldBack(t *testing.T, e *env, path, ctype string, head, rest []byte, sendRest bool) []string {
	t.Helper()
	c := dialRaw(t, e)
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", path, ctype, len(head)+len(rest))
	if _, err := c.Write(head); err != nil {
		t.Fatal(err)
	}
	// a guard against hanging for good, not what the test waits on
	c.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer while the rest of the body was held back: the server read the body before answering (#50): %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	rd := bufio.NewReader(resp.Body)
	var events []string
	next := func() (string, error) {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return "", err
			}
			if strings.HasPrefix(line, "data: ") {
				return strings.TrimSpace(line), nil
			}
		}
	}
	first, err := next()
	if err != nil {
		t.Fatalf("first event: %v", err)
	}
	events = append(events, first)
	if sendRest {
		if _, err := c.Write(rest); err != nil {
			t.Fatalf("sending the rest of the body: %v", err)
		}
	}
	for {
		ev, err := next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("the stream broke after %d events: %v", len(events), err)
		}
		events = append(events, ev)
	}
	return events
}

func wantWholeStream(t *testing.T, events []string) {
	t.Helper()
	if len(events) != duplexEvents+1 || events[len(events)-1] != "data: [DONE]" {
		t.Fatalf("got %d events ending %q, want %d and [DONE]", len(events), events[len(events)-1], duplexEvents+1)
	}
}

// bodyBytes is n bytes of a repeating pattern.
func bodyBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + i%26)
	}
	return b
}

func TestUpstreamBodyStillArrivingWhenTheAnswerStarts(t *testing.T) {
	e := duplexUpstream(t)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close() // loads alpha: /upstream never does
	b := bodyBytes(129 << 10)
	wantWholeStream(t, heldBack(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", b[:1<<10], b[1<<10:], true))
}

// multipartHeadRest is a multipart upload for alpha: the head holds the
// model field and the start of the file, the rest holds the file's rest.
func multipartHeadRest() (ctype string, head, rest []byte) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", "alpha")
	fw, _ := mw.CreateFormFile("file", "a.wav")
	fw.Write(bodyBytes(8 << 10))
	cut := buf.Len()
	fw.Write(bodyBytes(120 << 10))
	mw.Close()
	all := buf.Bytes()
	return mw.FormDataContentType(), all[:cut], all[cut:]
}

func TestMultipartUploadStillArrivingWhenTheAnswerStarts(t *testing.T) {
	e := duplexUpstream(t)
	ctype, head, rest := multipartHeadRest()
	wantWholeStream(t, heldBack(t, e, "/v1/audio/transcriptions", ctype, head, rest, true))
}

// A client that stops sending part-way through its body still gets the
// whole answer: the proxy's copy of the body to the upstream waits, the
// answer does not.
func TestUploadThatStopsMidBodyStillGetsTheWholeAnswer(t *testing.T) {
	e := duplexUpstream(t)
	ctype, head, rest := multipartHeadRest()
	wantWholeStream(t, heldBack(t, e, "/v1/audio/transcriptions", ctype, head, rest, false))
	e.post("/v1/chat/completions", chat("alpha")).Body.Close() // alpha loaded by now
	b := bodyBytes(129 << 10)
	wantWholeStream(t, heldBack(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", b[:1<<10], b[1<<10:], false))
}

// The images path wraps the writer (imageCounter); full duplex must reach
// the server's writer through it.
func TestFullDuplexReachesThroughTheImageCounter(t *testing.T) {
	inner := &duplexWriter{ResponseWriter: httptest.NewRecorder()}
	if err := http.NewResponseController(&imageCounter{ResponseWriter: inner}).EnableFullDuplex(); err != nil || !inner.on {
		t.Fatalf("err %v, reached %v", err, inner.on)
	}
}

type duplexWriter struct {
	http.ResponseWriter
	on bool
}

func (d *duplexWriter) EnableFullDuplex() error { d.on = true; return nil }

// A writer that cannot do full duplex is logged once, at debug level.
func TestNoFullDuplexIsLoggedOnceAtDebug(t *testing.T) {
	var buf syncBuf
	s := &Server{log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	s.noteDuplex(nil)
	s.noteDuplex(fmt.Errorf("%w", http.ErrNotSupported))
	s.noteDuplex(fmt.Errorf("%w", http.ErrNotSupported))
	if out := buf.String(); strings.Count(out, "full duplex not available") != 1 || !strings.Contains(out, "level=DEBUG") {
		t.Fatalf("log: %s", out)
	}
}
