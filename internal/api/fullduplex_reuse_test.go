package api

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// No byte of a passed-through body is ever parsed as a new request (first
// review of PR #56, S1). The client sends the start of its body, reads the
// whole answer up to "[DONE]", and only then sends the rest of the body,
// whose first bytes are a well-formed request (GET /smuggled-from-the-body),
// followed on the same connection by a real next request. The server
// answers neither: a connection that carried a pass-through body is
// closed after its answer (fullduplex.go, closeAfterPassThrough). An
// answer to the request inside the body (404) or to its leftover bytes
// (400) would mean the body was cut and the connection reused.
func TestNoBodyByteIsParsedAsARequest(t *testing.T) {
	smuggled := []byte("GET /smuggled-from-the-body HTTP/1.1\r\nHost: x\r\n\r\n")
	pad := func(n int) []byte { return append(append([]byte{}, smuggled...), bodyBytes(n)...) }
	t.Run("upstream", func(t *testing.T) {
		e := duplexUpstream(t)
		e.post("/v1/chat/completions", chat("alpha")).Body.Close() // loads alpha: /upstream never does
		afterTheStream(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", bodyBytes(1<<10), pad(100<<10))
	})
	t.Run("multipart", func(t *testing.T) {
		e := duplexUpstream(t)
		ctype, head, rest := multipartHeadRest()
		afterTheStream(t, e, "/v1/audio/transcriptions", ctype, head, append(pad(0), rest...))
	})
}

// afterTheStream: see TestNoBodyByteIsParsedAsARequest.
func afterTheStream(t *testing.T, e *env, path, ctype string, head, rest []byte) {
	t.Helper()
	c := dialRaw(t, e)
	c.SetDeadline(time.Now().Add(10 * time.Second)) // a guard, not what the test waits on
	fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", path, ctype, len(head)+len(rest))
	if _, err := c.Write(head); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("first answer: %v %v", resp, err)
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
	// the whole answer is in; now the rest of the body, then a real request
	if _, err := c.Write(append(append([]byte{}, rest...), realNext...)); err != nil {
		// the server may already have closed the connection: nothing can be
		// misread then
		t.Logf("writing the rest: %v", err)
	}
	io.Copy(io.Discard, rd) // the first answer's end, if it has not come yet
	resp.Body.Close()
	wantClosedAfter(t, resp, br) // a pass-through request's connection is never reused
}
