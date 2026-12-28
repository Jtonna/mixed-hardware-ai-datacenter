package api

import (
	"net/http"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/proxy"
)

// passThroughBody reports whether r's body may be passed through to an
// upstream as it arrives, the requests on which the proxy enables full
// duplex (proxy/fullduplex.go): /upstream with a body, and a multipart
// upload to /v1 (past its prefix). Only HTTP/1 (r.ProtoMajor): Potluck's
// listener serves HTTP/1 only (no TLS, no h2c), and on HTTP/2 a stream's
// body never shares the connection's bytes with the next request, so
// nothing is set there (Connection is not an HTTP/2 header).
func passThroughBody(r *http.Request) bool {
	if r.ProtoMajor != 1 || r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return false
	}
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/upstream/"):
		return true
	case strings.HasPrefix(p, "/v1/"):
		return proxy.IsMultipart(r)
	}
	return false
}

// closeAfterPassThrough: a connection that carried a pass-through body is
// never reused. Under full duplex Go's server skips its own guard against
// reading leftover body bytes as the next request (net/http server.go,
// chunkWriter.writeHeader: "whatever remains on the wire must not be
// parsed as another HTTP request"), and what is left (body.Close) does not
// stop reuse after a body read that failed with anything but EOF: a
// forward that fails before the upstream read the body, a read deadline,
// a malformed chunk. So every answer to such a request says
// "Connection: close", set here before any handler can write: the
// streamed answer, an error, a refusal, a queue timeout, the implicit
// answer of a handler that wrote nothing. Go then closes the connection
// after the reply (server.go: `if header.get("Connection") == "close" ...
// w.closeAfterReply = true`). The client opens a new connection for its
// next request. JSON routes and requests with no body keep keep-alive.
func closeAfterPassThrough(w http.ResponseWriter, r *http.Request) {
	if passThroughBody(r) {
		w.Header().Set("Connection", "close")
	}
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
