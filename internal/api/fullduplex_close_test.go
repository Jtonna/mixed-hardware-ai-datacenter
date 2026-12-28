package api

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A connection that carried a pass-through body is never reused
// (fullduplex.go, closeAfterPassThrough; second review of PR #56, M1).

// hiddenRequest is a well-formed request inside a body: it must never be
// answered.
const hiddenRequest = "GET /smuggled-from-the-body HTTP/1.1\r\nHost: x\r\n\r\n"

// realNext is a real next request on the same connection.
const realNext = "GET /the-real-next-request HTTP/1.1\r\nHost: x\r\n\r\n"

// wantClosedAfter checks the end of a pass-through request on a raw
// connection: its answer said "Connection: close", and after it the server
// answered nothing more (not the request hidden in the body, not the real
// next one) and closed the connection.
func wantClosedAfter(t *testing.T, resp *http.Response, br *bufio.Reader) {
	t.Helper()
	if !resp.Close { // set from "Connection: close", which ReadResponse then removes from the header
		t.Errorf("the answer to a pass-through request did not say Connection: close")
	}
	var more []string
	for {
		r, err := http.ReadResponse(br, nil)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Errorf("the server kept the connection open after the answer")
			}
			break
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		more = append(more, fmt.Sprintf("%d %s", r.StatusCode, strings.TrimSpace(string(b))))
	}
	if len(more) > 0 {
		t.Fatalf("after a pass-through request the server answered %q on the same connection", more)
	}
}

// refusedPort is a loopback port nothing listens on.
func refusedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// rawPost opens a connection, sends a POST's head and the first part of
// its body, and returns the connection with a 10 s guard on it.
func rawPost(t *testing.T, e *env, path, ctype string, total int, extra string, first []byte) (net.Conn, *bufio.Reader) {
	t.Helper()
	c := dialRaw(t, e)
	c.SetDeadline(time.Now().Add(10 * time.Second)) // a guard, not what the test waits on
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\n%s", path, ctype, extra)
	if total >= 0 {
		fmt.Fprintf(c, "Content-Length: %d\r\n", total)
	}
	io.WriteString(c, "\r\n")
	if _, err := c.Write(first); err != nil {
		t.Fatal(err)
	}
	return c, bufio.NewReader(c)
}

// (a) The reviewer's case: a multipart upload whose forward fails before
// the upstream reads the body (the instance's address refuses), with the
// rest of the upload, under 256 KiB, held back until the answer; the rest
// begins with a well-formed request, and a real request follows.
func TestFailedMultipartForwardClosesTheConnection(t *testing.T) {
	e := duplexUpstream(t)
	e.launcher.port = refusedPort(t) // before alpha loads: its address refuses
	ctype, head, rest := multipartHeadRest()
	rest = append([]byte(hiddenRequest), rest...)
	c, br := rawPost(t, e, "/v1/audio/transcriptions", ctype, len(head)+len(rest), "", head)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer to the failed forward: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// the forward's failure, not an empty 200: the prefetch's own read cut
	// cancelled the context, which is not the client leaving (#65)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), "upstream request failed") {
		t.Errorf("status %d %q, want the 502 of the failed forward", resp.StatusCode, b)
	}
	c.Write(append(rest, realNext...)) // may fail: the server may have closed already
	wantClosedAfter(t, resp, br)
}

// (b) The same for /upstream with a body: the instance is ready, its
// address refuses.
func TestFailedUpstreamForwardClosesTheConnection(t *testing.T) {
	e := duplexUpstream(t)
	e.launcher.port = refusedPort(t)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close() // loads alpha (its forward fails)
	b := bodyBytes(100 << 10)
	rest := append([]byte(hiddenRequest), b...)
	c, br := rawPost(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", 1024+len(rest), "", bodyBytes(1024))
	c.Write(append(rest, realNext...)) // all of it: the transport's close drains a body it never read
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer to the failed forward: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status %d, want 502", resp.StatusCode)
	}
	wantClosedAfter(t, resp, br)
}

// (c) A chunked /upstream body that turns malformed after the answer has
// been sent: the bytes after the bad chunk are never read as a request.
func TestMalformedChunkedBodyAfterTheAnswerClosesTheConnection(t *testing.T) {
	e := duplexUpstream(t)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	c, br := rawPost(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", -1, "Transfer-Encoding: chunked\r\n", []byte("400\r\n"+string(bodyBytes(1024))+"\r\n"))
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no first answer: %v", err)
	}
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	rd := bufio.NewReader(resp.Body)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended before [DONE]: %v", err)
		}
		if strings.TrimSpace(line) == "data: [DONE]" {
			break
		}
	}
	c.Write([]byte("zz\r\n" + hiddenRequest + realNext)) // "zz" is no chunk size
	io.Copy(io.Discard, rd)
	resp.Body.Close()
	wantClosedAfter(t, resp, br)
}

// (d) The normal path: the answer says Connection: close, the stream
// arrives byte for byte, and the server closes (EOF) after the final
// chunk.
func TestPassThroughStreamIsWholeAndThenClosed(t *testing.T) {
	var want strings.Builder
	for i := 0; i < duplexEvents; i++ {
		fmt.Fprintf(&want, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\n\n", i)
	}
	want.WriteString("data: [DONE]\n\n")
	for _, route := range []string{"upstream", "multipart"} {
		t.Run(route, func(t *testing.T) {
			e := duplexUpstream(t)
			e.post("/v1/chat/completions", chat("alpha")).Body.Close()
			path, ctype, head, rest := "/upstream/alpha/v1/stream", "application/octet-stream", bodyBytes(1024), bodyBytes(64<<10)
			if route == "multipart" {
				path = "/v1/audio/transcriptions"
				ctype, head, rest = multipartHeadRest()
			}
			c, br := rawPost(t, e, path, ctype, len(head)+len(rest), "", head)
			// no next request behind it: real clients wait for the answer, and
			// bytes the server never reads turn its close into a reset that
			// can cut the answer's end (the PR's stated cost)
			c.Write(rest)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("no answer: %v", err)
			}
			if resp.StatusCode != 200 {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status %d: %s", resp.StatusCode, b)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(got) != want.String() {
				t.Fatalf("the stream (%d bytes, err %v) is not the upstream's %d bytes", len(got), err, want.Len())
			}
			wantClosedAfter(t, resp, br)
		})
	}
}

// (e) A JSON route and an /upstream GET with no body keep the connection:
// two requests on one connection, both answered.
func TestBodylessAndJSONRequestsKeepTheConnection(t *testing.T) {
	e := duplexUpstream(t)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	c := dialRaw(t, e)
	c.SetDeadline(time.Now().Add(10 * time.Second))
	body := chat("alpha")
	fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	io.WriteString(c, "GET /upstream/alpha/props HTTP/1.1\r\nHost: x\r\n\r\n")
	br := bufio.NewReader(c)
	for i, what := range []string{"the JSON chat", "the bodiless /upstream GET"} {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%s: no answer on the same connection: %v", what, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || resp.Close {
			t.Fatalf("%s (request %d): status %d, close %v", what, i+1, resp.StatusCode, resp.Close)
		}
	}
}

// passThroughExit sends a whole pass-through request on its own
// connection, reads the answer, then sends a real next request: the answer
// must say Connection: close and nothing more may come (wantClosedAfter).
// It returns the answer's status.
func passThroughExit(t *testing.T, e *env, path, ctype string, body []byte) int {
	t.Helper()
	return passThroughExitWith(t, e, path, ctype, "", body)
}

// passThroughExitWith is passThroughExit with extra header lines.
func passThroughExitWith(t *testing.T, e *env, path, ctype, extra string, body []byte) int {
	t.Helper()
	c, br := rawPost(t, e, path, ctype, len(body), extra, nil)
	go c.Write(body) // the server may answer before it has read it all
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	c.Write([]byte(realNext)) // may fail: the server may have closed already
	wantClosedAfter(t, resp, br)
	return resp.StatusCode
}

// multipartFor is a whole multipart upload; with model "" it has no model
// field.
func multipartFor(model string, fileBytes int) (string, []byte) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if model != "" {
		mw.WriteField("model", model)
	}
	fw, _ := mw.CreateFormFile("file", "a.wav")
	fw.Write(bodyBytes(fileBytes))
	mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

// Every way out of a pass-through request before or without the forward
// says Connection: close too, not only the streamed answer and the failed
// forward: the header is set where ServeHTTP starts, before any handler
// can write.
func TestEveryExitOfAPassThroughRequestClosesTheConnection(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		model      string // multipart when path starts with /v1/
		want       int
	}{
		{"upstream, unknown model", "/upstream/nosuch/v1/stream", "", http.StatusNotFound},
		{"upstream, no instance", "/upstream/gamma/v1/stream", "", http.StatusServiceUnavailable},
		{"multipart, unknown model", "/v1/audio/transcriptions", "nosuch", http.StatusNotFound},
		{"multipart, no model field", "/v1/audio/transcriptions", "", http.StatusBadRequest},
		{"multipart, prefix over the cap", "/v1/audio/transcriptions", "-", http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := duplexUpstream(t, func(o *Options) { o.Limits.MaxMultipartPrefix = 64 << 10 })
			ctype, body := "application/octet-stream", bodyBytes(32<<10)
			switch {
			case tc.model == "-": // the file comes before the model field
				var buf bytes.Buffer
				mw := multipart.NewWriter(&buf)
				fw, _ := mw.CreateFormFile("file", "a.wav")
				fw.Write(bodyBytes(128 << 10))
				mw.WriteField("model", "alpha")
				mw.Close()
				ctype, body = mw.FormDataContentType(), buf.Bytes()
			case strings.HasPrefix(tc.path, "/v1/"):
				ctype, body = multipartFor(tc.model, 32<<10)
			}
			if got := passThroughExit(t, e, tc.path, ctype, body); got != tc.want {
				t.Errorf("status %d, want %d (not the exit under test)", got, tc.want)
			}
		})
	}
}

// The exits before any handler of the route and in the queue: a key
// refused at identify, the shutdown refusal, a queue timeout.
func TestEarlierExitsOfAPassThroughRequestCloseTheConnection(t *testing.T) {
	t.Run("a key refused at identify", func(t *testing.T) {
		e := duplexUpstream(t) // no database: any key is refused
		ctype, body := multipartFor("alpha", 32<<10)
		if got := passThroughExitWith(t, e, "/v1/audio/transcriptions", ctype, "X-Agent-Key: plk_not-a-key\r\n", body); got != http.StatusServiceUnavailable {
			t.Errorf("status %d, want 503 (database_unavailable at identify)", got)
		}
	})
	t.Run("shutting down", func(t *testing.T) {
		e := duplexUpstream(t)
		e.api.BeginShutdown()
		ctype, body := multipartFor("alpha", 32<<10)
		if got := passThroughExit(t, e, "/v1/audio/transcriptions", ctype, body); got != http.StatusServiceUnavailable {
			t.Errorf("status %d, want 503 (shutting down)", got)
		}
	})
	t.Run("queue timeout", func(t *testing.T) {
		q := newQueuedEnv(t)
		short := *q.cfg
		short.Defaults.QueueTimeout = time.Second
		q.sched.ApplyConfig(&short)
		q.busyAlpha() // beta:64k must wait
		ctype, body := multipartFor("beta:64k", 32<<10)
		if got := passThroughExit(t, q.env, "/v1/audio/transcriptions", ctype, body); got != http.StatusServiceUnavailable {
			t.Errorf("status %d, want 503 (queue_timeout)", got)
		}
	})
}
