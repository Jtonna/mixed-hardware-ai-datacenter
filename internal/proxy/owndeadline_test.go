package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// hangAddr is an upstream address whose dial never completes until its
// context ends. The shared transport's dialer is wrapped for it alone,
// once, before any test runs (a swap and restore would race with dials
// still running in the transport).
const hangAddr = "upstream-that-hangs.invalid:1"

func init() {
	orig := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == hangAddr {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return orig(ctx, network, addr)
	}
}

// A deadline the caller put on the forward's context (the images request
// timeout) runs out before the upstream has read any of a multipart upload
// that is still arriving: the dial hangs, the prefetch is still pumping,
// and the transport's close of the body runs the prefetch's interrupt
// (Options.ReadCut). Forward must write nothing and report 499, so that
// the caller gives that deadline's own answer (the api's 504), not a 502
// "context deadline exceeded"; and the answer still says Connection:
// close. Issue #65, PR #56's release review.
func TestForwardOwnDeadlineLeavesTheAnswerToTheCaller(t *testing.T) {
	res := make(chan Result, 1)
	f := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = MarkPassThrough(w, r, false)
		ex, err := Extract(r, Limits{})
		if err != nil {
			t.Errorf("extract: %v", err)
			return
		}
		defer ex.Body.Close()
		var cut atomic.Bool
		ex.Prefetch(func(error) {}, func() { // as the api does
			cut.Store(true)
			http.NewResponseController(w).SetReadDeadline(time.Now())
		})
		ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
		defer cancel()
		got := Forward(w, r.WithContext(ctx), Options{Addr: hangAddr, Body: ex.Body, ReadCut: cut.Load})
		if got.Status == 499 && ctx.Err() == context.DeadlineExceeded {
			WriteError(w, http.StatusGatewayTimeout, "the image request ran longer than images_request_timeout", "server_error", "timeout", nil)
		}
		res <- got
	}))
	defer f.Close()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", "m")
	fw, _ := mw.CreateFormFile("image", "a.png")
	fw.Write(bytes.Repeat([]byte("i"), 8<<10))
	cut := buf.Len()
	fw.Write(bytes.Repeat([]byte("j"), 120<<10))
	mw.Close()
	all := buf.Bytes()
	c, err := net.Dial("tcp", strings.TrimPrefix(f.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second)) // a guard, not what the test waits on
	fmt.Fprintf(c, "POST /v1/images/edits HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n", mw.FormDataContentType(), len(all))
	c.Write(all[:cut])
	go func() { // still uploading, slowly, past the deadline
		rest := all[cut:]
		for i := 0; i < len(rest); i += 4 << 10 {
			if _, err := c.Write(rest[i:min(i+4<<10, len(rest))]); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(b), "images_request_timeout") {
		t.Fatalf("status %d %s, want the caller's 504", resp.StatusCode, b)
	}
	if !resp.Close {
		t.Errorf("the answer did not say Connection: close")
	}
	select {
	case r := <-res:
		if r.ClientLeft {
			t.Errorf("our own deadline was taken for the client leaving: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Forward did not return")
	}
}
