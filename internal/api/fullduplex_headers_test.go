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

// Nothing the upstream sends can take Connection: close off the answer to
// a pass-through request (third review of PR #56, S1): not a 1xx, which
// httputil.ReverseProxy passes on and then clears the whole response
// header map for (Got1xxResponse), and not an upstream's own Connection
// header.

// readingUpstream reads the whole request body (Go's server sends
// "100 Continue" at that first read when the request has Expect), then
// answers with the extra headers given.
func readingUpstream(t *testing.T, extra http.Header) *env {
	return newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notUnderTest(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		for k, vs := range extra {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"read":%d}`, len(b))
	}))
}

// finalAnswer reads past any 1xx answers to the final one; it returns it
// and how many 1xx came first.
func finalAnswer(t *testing.T, br *bufio.Reader) (*http.Response, int) {
	t.Helper()
	for n := 0; ; n++ {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("no final answer: %v", err)
		}
		if resp.StatusCode >= 200 {
			return resp, n
		}
	}
}

func TestUpstream100ContinueKeepsConnectionClose(t *testing.T) {
	e := readingUpstream(t, nil)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close() // loads alpha
	body := bodyBytes(64 << 10)
	c, br := rawPost(t, e, "/upstream/alpha/v1/chat/completions", "application/octet-stream", len(body), "Expect: 100-continue\r\n", nil)
	c.Write(body)
	resp, infos := finalAnswer(t, br)
	if infos == 0 {
		t.Fatalf("no 1xx came before the answer: not the case under test")
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != fmt.Sprintf(`{"read":%d}`, len(body)) {
		t.Fatalf("answer %d %q", resp.StatusCode, b)
	}
	c.Write([]byte(realNext))
	wantClosedAfter(t, resp, br)
}

func TestUpstreamKeepAliveHeaderKeepsConnectionClose(t *testing.T) {
	e := readingUpstream(t, http.Header{"Connection": {"keep-alive"}, "Keep-Alive": {"timeout=5"}})
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	body := bodyBytes(8 << 10)
	c, br := rawPost(t, e, "/upstream/alpha/v1/chat/completions", "application/octet-stream", len(body), "", body)
	resp, _ := finalAnswer(t, br)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if v := resp.Header.Get("Keep-Alive"); v != "" {
		t.Errorf("the upstream's Keep-Alive %q reached the client", v)
	}
	c.Write([]byte(realNext))
	wantClosedAfter(t, resp, br)
}

// A 1xx and then a failed answer: after the 1xx cleared the header map,
// the 502 still says Connection: close.
func TestUpstream1xxThenFailureKeepsConnectionClose(t *testing.T) {
	e := newEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if notUnderTest(w, r) {
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1/stream") {
			io.WriteString(w, `{}`)
			return
		}
		io.ReadAll(r.Body)
		w.WriteHeader(http.StatusEarlyHints) // written at once; a Flush would add a 200
		time.Sleep(20 * time.Millisecond)
		panic(http.ErrAbortHandler) // the upstream drops the connection: the proxy answers 502
	}))
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	body := bodyBytes(8 << 10)
	c, br := rawPost(t, e, "/upstream/alpha/v1/stream", "application/octet-stream", len(body), "", body)
	resp, infos := finalAnswer(t, br)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if infos == 0 || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("%d 1xx, then status %d: not the case under test", infos, resp.StatusCode)
	}
	c.Write([]byte(realNext))
	wantClosedAfter(t, resp, br)
}
