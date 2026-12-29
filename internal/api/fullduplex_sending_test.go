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

// A client that is still sending its body while the answer comes, and
// does not pipeline anything behind it (third review of PR #56, S3).

// sendSlowly writes b in pieces with short pauses, as an upload client
// does; write errors end it (the server may have closed).
func sendSlowly(c io.Writer, b []byte, pieces int) {
	step := (len(b) + pieces - 1) / pieces
	for i := 0; i < len(b); i += step {
		if _, err := c.Write(b[i:min(i+step, len(b))]); err != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The streamed answer of /upstream with a body: the upstream sends its
// first event, reads the whole body while the client is still sending it,
// then sends the rest. The client gets every byte, then the close.
func TestClientStillSendingGetsTheWholeStream(t *testing.T) {
	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close") // see duplexUpstream
		if notUnderTest(w, r) {
			return
		}
		if r.URL.Path != "/v1/stream" {
			io.WriteString(w, `{}`)
			return
		}
		http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		n, _ := io.Copy(io.Discard, r.Body)
		for i := 0; i < duplexEvents; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\n\n", i)
		}
		fmt.Fprintf(w, "data: read %d\n\ndata: [DONE]\n\n", n)
	}))
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	body := bodyBytes(200 << 10)
	var want strings.Builder
	want.WriteString("data: first\n\n")
	for i := 0; i < duplexEvents; i++ {
		fmt.Fprintf(&want, "data: {\"choices\":[{\"delta\":{\"content\":\"t%d\"}}]}\n\n", i)
	}
	fmt.Fprintf(&want, "data: read %d\n\ndata: [DONE]\n\n", len(body))
	c, br := rawPost(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", len(body), "", body[:1<<10])
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("answer: %v %v", resp, err)
	}
	go sendSlowly(c, body[1<<10:], 40) // still sending while the answer comes
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(got) != want.String() {
		t.Fatalf("the stream (%d bytes, err %v) is not the upstream's %d bytes", len(got), err, want.Len())
	}
	wantClosedAfter(t, resp, bufio.NewReader(c))
}

// A multipart upload whose forward fails (the address refuses) while the
// client is still sending, without waiting for the answer: the client
// gets the whole 502. The connection is then closed at once with the rest
// of the upload unread (Go lingers only after its own early close or a
// hit limit), so on a slow network a reset could still cut that answer
// before the client reads it; on loopback it arrived whole in 200 of 200
// runs (#65 has that part).
func TestClientStillSendingWhenTheForwardFails(t *testing.T) {
	e := duplexUpstream(t)
	e.launcher.port = refusedPort(t)
	ctype, head, rest := multipartHeadRest()
	c, br := rawPost(t, e, "/v1/audio/transcriptions", ctype, len(head)+len(rest), "", head)
	go sendSlowly(c, rest, 40)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), "upstream request failed") {
		t.Fatalf("status %d %q (read error %v), want the whole 502", resp.StatusCode, b, err)
	}
	if !resp.Close {
		t.Errorf("the answer did not say Connection: close")
	}
}
