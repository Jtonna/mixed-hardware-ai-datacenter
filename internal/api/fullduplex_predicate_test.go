package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// duplexSpy records whether anything asked for full duplex on its writer
// (http.ResponseController finds EnableFullDuplex on it first).
type duplexSpy struct {
	http.ResponseWriter
	on *atomic.Bool
}

func (d duplexSpy) EnableFullDuplex() error {
	d.on.Store(true)
	return http.NewResponseController(d.ResponseWriter).EnableFullDuplex()
}

func (d duplexSpy) Flush() { http.NewResponseController(d.ResponseWriter).Flush() }

func (d duplexSpy) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// One decision (proxy.MarkPassThrough) gives a request both full duplex
// and Connection: close, or neither: no request gets one without the
// other (third review of PR #56, N1). Every row reaches Forward.
func TestFullDuplexAndConnectionCloseGoTogether(t *testing.T) {
	e := duplexUpstream(t)
	e.post("/v1/chat/completions", chat("alpha")).Body.Close()
	var on atomic.Bool
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.api.ServeHTTP(duplexSpy{w, &on}, r)
	}))
	t.Cleanup(front.Close)
	upload, uploadBody := multipartFor("alpha", 32<<10)
	for _, c := range []struct {
		name, method, path, ctype string
		body                      io.Reader
		want                      bool
	}{
		{"JSON chat", "POST", "/v1/chat/completions", "application/json", strings.NewReader(chat("alpha")), false},
		{"multipart upload", "POST", "/v1/audio/transcriptions", upload, bytes.NewReader(uploadBody), true},
		{"/upstream with a body", "POST", "/upstream/alpha/v1/stream", "application/octet-stream", bytes.NewReader(bodyBytes(8 << 10)), true},
		{"/upstream chunked body", "POST", "/upstream/alpha/v1/stream", "application/octet-stream", io.MultiReader(strings.NewReader("abc")), true},
		{"/upstream JSON body (sent on as it is)", "POST", "/upstream/alpha/v1/chat/completions", "application/json", strings.NewReader(chat("alpha")), true},
		{"/upstream Content-Length 0", "POST", "/upstream/alpha/v1/stream", "application/octet-stream", http.NoBody, false},
		{"/upstream GET with no body", "GET", "/upstream/alpha/props", "", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			on.Store(false)
			req, err := http.NewRequest(c.method, front.URL+c.path, c.body)
			if err != nil {
				t.Fatal(err)
			}
			if c.ctype != "" {
				req.Header.Set("Content-Type", c.ctype)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: the row does not reach Forward", resp.StatusCode)
			}
			if duplex := on.Load(); duplex != c.want || resp.Close != c.want {
				t.Errorf("full duplex %v, Connection: close %v; want both %v", duplex, resp.Close, c.want)
			}
		})
	}
}
