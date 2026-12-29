package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// An images edit (a multipart upload, passed through as it arrives) whose
// upload is still arriving when one of Potluck's own deadlines runs out
// gets that deadline's answer, not a 502 "context canceled", and its
// connection is closed (issue #65; PR #56's release review).

// editHeadRest is a multipart images edit for model: the head holds the
// model field and the start of the image, the rest the image's rest.
func editHeadRest(model string) (ctype string, head, rest []byte) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", model)
	mw.WriteField("prompt", "p")
	fw, _ := mw.CreateFormFile("image", "a.png")
	fw.Write(bytes.Repeat([]byte("i"), 8<<10))
	cut := buf.Len()
	fw.Write(bytes.Repeat([]byte("j"), 120<<10))
	mw.Close()
	all := buf.Bytes()
	return mw.FormDataContentType(), all[:cut], all[cut:]
}

// heldUpload sends the head of a multipart upload on its own connection
// and returns the connection, holding the rest back.
func heldUpload(t *testing.T, c *scriptCluster, path, ctype string, head, rest []byte) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(c.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(20 * time.Second)) // a guard, not what the test waits on
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", path, ctype, len(head)+len(rest))
	if _, err := conn.Write(head); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

// dripUpload sends b in pieces, pause apart, as a slow upload does; write
// errors end it (the server may have closed). done closes when it ends.
func dripUpload(conn net.Conn, b []byte, pieces int, pause time.Duration) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		step := (len(b) + pieces - 1) / pieces
		for i := 0; i < len(b); i += step {
			if _, err := conn.Write(b[i:min(i+step, len(b))]); err != nil {
				return
			}
			time.Sleep(pause)
		}
	}()
	return done
}

// wantAnswerThenClosed reads the answer, checks its status and body text
// and that it said Connection: close; then (once sent, if not nil, has
// closed) sends the rest of the upload and a real next request: nothing
// more may be answered, and the connection must end.
func wantAnswerThenClosed(t *testing.T, conn net.Conn, br *bufio.Reader, sent <-chan struct{}, rest []byte, status int, text string) {
	t.Helper()
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("no answer while the upload was still arriving: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != status || !strings.Contains(string(b), text) {
		t.Fatalf("status %d %s, want %d with %q", resp.StatusCode, b, status, text)
	}
	if !resp.Close {
		t.Errorf("the answer did not say Connection: close")
	}
	if sent != nil {
		<-sent
	}
	conn.Write(append(append([]byte{}, rest...), "GET /health HTTP/1.1\r\nHost: x\r\n\r\n"...)) // may fail: closed already
	if r, err := http.ReadResponse(br, nil); err == nil {
		t.Fatalf("the server answered %d on the same connection after a pass-through upload", r.StatusCode)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("the server kept the connection open after the answer")
	}
}

// requestRow waits for the request log's ended row of profile at path.
func requestRow(t *testing.T, c *scriptCluster, profile, path string) map[string]any {
	t.Helper()
	var row map[string]any
	c.waitFor("the request's row", 10*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=" + profile)
		if json.Unmarshal([]byte(b), &page) != nil {
			return false
		}
		for _, r := range page.Requests {
			if r["path"] == path && r["status"] != "running" && r["status"] != "queued" {
				row = r
				return true
			}
		}
		return false
	})
	return row
}

func TestImagesEditTimeoutWhileUploadingIs504(t *testing.T) {
	c := startScriptClusterWith(t, "  images_request_timeout: 1s\n", "  toy-img:\n    kind: script\n"+toyScript("ps5-a", "images", 3000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	if status, body := c.post("/v1/images/generations", `{"model":"toy-img","prompt":"warm"}`); status != 200 {
		t.Fatalf("load: %d %s", status, body)
	}
	ctype, head, rest := editHeadRest("toy-img")
	conn, br := heldUpload(t, c, "/v1/images/edits", ctype, head, rest)
	// the engine reads the whole upload before it answers, and the rest
	// arrives over about 3 s, the whole of it: images_request_timeout (1 s)
	// runs out while the client is still uploading
	sent := dripUpload(conn, rest, 30, 100*time.Millisecond)
	wantAnswerThenClosed(t, conn, br, sent, nil, http.StatusGatewayTimeout, "the image request ran longer than images_request_timeout")
	row := requestRow(t, c, "toy-img", "/v1/images/edits")
	// the row says what the client got: the 504, classified failed/timeout
	if row["status"] != "failed" || row["reason"] != "timeout" || row["http_status"] != float64(http.StatusGatewayTimeout) {
		t.Fatalf("the row is %v / %v / http_status %v, want failed / timeout / 504: %v", row["status"], row["reason"], row["http_status"], row)
	}
}

// A queue timeout while the upload is still arriving: the waiting edit is
// refused with the queue's 503 (the answer is written before anything is
// forwarded), and the connection closes.
func TestImagesEditQueueTimeoutWhileUploadingIs503(t *testing.T) {
	c := startScriptCluster(t, "  toy-img:\n    kind: script\n"+toyScript("ps5-a", "images", 3000),
		[]map[string]any{node("02:00:00:00:00:01", "ps5-a", 14000)}, nil)
	if status, body := c.post("/v1/images/generations", `{"model":"toy-img","prompt":"warm"}`); status != 200 {
		t.Fatalf("load: %d %s", status, body)
	}
	// the cluster's config says 60 s; the setting is changed while it runs
	if status, body, _ := c.do("PATCH", "/api/config/settings", `{"queue_timeout":"1s"}`); status != 200 {
		t.Fatalf("queue_timeout: %d %s", status, body)
	}
	busy := make(chan struct{})
	go func() { // an images instance takes one request at a time
		defer close(busy)
		c.post("/v1/images/generations", `{"model":"toy-img","prompt":"p","fake_delay_ms":4000}`)
	}()
	c.waitFor("the instance busy", 5*time.Second, func() bool {
		var page struct{ Requests []map[string]any }
		_, b := c.get("/api/requests?profile=toy-img")
		json.Unmarshal([]byte(b), &page)
		for _, r := range page.Requests {
			if r["status"] == "running" {
				return true
			}
		}
		return false
	})
	ctype, head, rest := editHeadRest("toy-img")
	conn, br := heldUpload(t, c, "/v1/images/edits", ctype, head, rest)
	wantAnswerThenClosed(t, conn, br, nil, rest, http.StatusServiceUnavailable, "queue_timeout")
	<-busy
	// the row says what the client got: the queue's 503
	if row := requestRow(t, c, "toy-img", "/v1/images/edits"); row["http_status"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("the row's http_status is %v, want 503: %v", row["http_status"], row)
	}
}
