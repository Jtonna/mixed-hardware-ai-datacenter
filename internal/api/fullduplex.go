package api

import (
	"net/http"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
)

// markPassThrough marks a request whose body is passed through to an
// upstream as it arrives (proxy.MarkPassThrough, the one decision): on
// /upstream its own body, on /v1 a multipart upload. The mark sets
// "Connection: close" here, before any handler can write, so every way
// out has it (the streamed answer, an error, a refusal, a queue timeout,
// the implicit answer of a handler that wrote nothing), and Forward
// enables full duplex for exactly the marked requests. JSON routes and
// requests with no body keep keep-alive.
func markPassThrough(w http.ResponseWriter, r *http.Request) *http.Request {
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/upstream/"):
		return proxy.MarkPassThrough(w, r, true)
	case strings.HasPrefix(p, "/v1/"):
		return proxy.MarkPassThrough(w, r, false)
	}
	return r
}

// noteDuplex logs, once per server and at debug level, that a request whose
// body is passed through could not get full duplex (proxy/fullduplex.go):
// a writer in the chain without Unwrap. The request itself went on as
// before and is never failed for it.
func (s *Server) noteDuplex(err error) {
	if err == nil {
		return
	}
	s.duplexOnce.Do(func() {
		s.log.Debug("full duplex not available: a request body still arriving may be cut when the answer starts", "err", err)
	})
}
