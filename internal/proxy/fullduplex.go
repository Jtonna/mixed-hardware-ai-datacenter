package proxy

import (
	"context"
	"net/http"
)

// By default Go's HTTP/1 server, when a handler begins its answer with
// part of the request body still unread, reads that rest itself (up to
// 256 KiB; above that it only marks the connection to close) and closes
// the body. When the body is being passed through to the upstream, the
// copy to the upstream then comes up short, the transport drops the
// upstream connection and the client's stream breaks (issue #50); a client
// that sends the rest of its body only once the answer has begun waits
// forever, because the server holds the answer back until it has read it.
//
// Full duplex leaves the body to the handler, so the upstream gets every
// byte while the answer streams. It is asked for only where the body is
// passed through as it arrives, the requests MarkPassThrough marked: the
// request's own body (/upstream with a body) or a multipart upload past
// its prefix. A JSON body is replayed from memory and has nothing left to
// read. Deadlines are not touched.

// PassesBodyThrough is the one decision whether r's body is passed on to
// the upstream as it arrives: the requests that get full duplex (Forward)
// and whose connection is never reused (MarkPassThrough). rawBody says
// what the caller's route does with a body: true where the request's own
// body is sent on as it is (/upstream), false where only a multipart
// upload is, past its prefix (/v1: a JSON body is read whole and replayed
// from memory). HTTP/1 only: on HTTP/2 a stream's body never shares the
// connection's bytes with the next request, and Connection is not an
// HTTP/2 header (Potluck's listener serves HTTP/1 only anyway).
func PassesBodyThrough(r *http.Request, rawBody bool) bool {
	if r.ProtoMajor != 1 || r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return false
	}
	return rawBody || IsMultipart(r)
}

type passThroughKey struct{}

// MarkPassThrough makes the decision (PassesBodyThrough) once for r. For a
// request that passes its body through it sets "Connection: close" on w
// and returns r carrying the decision, which Forward follows: full duplex
// for exactly the marked requests, and the header again on their final
// answer. Call it before anything can write to w.
//
// A connection that carried such a body is never reused. Under full duplex
// Go's server skips its own guard against reading leftover body bytes as
// the next request (net/http server.go, chunkWriter.writeHeader: "whatever
// remains on the wire must not be parsed as another HTTP request"), and
// what is left (body.Close) does not stop reuse after a body read that
// failed with anything but EOF: a forward that failed before the upstream
// read the body, a read deadline, a malformed chunk. Go closes after the
// reply when the handler set the header (server.go:1389-1391:
// `if header.get("Connection") == "close" || !keepAlivesEnabled {
// w.closeAfterReply = true }`).
func MarkPassThrough(w http.ResponseWriter, r *http.Request, rawBody bool) *http.Request {
	if !PassesBodyThrough(r, rawBody) {
		return r
	}
	w.Header().Set("Connection", "close")
	return r.WithContext(context.WithValue(r.Context(), passThroughKey{}, true))
}

// markedPassThrough reports whether MarkPassThrough marked r.
func markedPassThrough(r *http.Request) bool {
	v, _ := r.Context().Value(passThroughKey{}).(bool)
	return v
}

// fullDuplex asks the server to leave the request body to the handler. It
// must run before the first write. A writer that cannot (a wrapper without
// Unwrap, a test recorder) returns an error that is http.ErrNotSupported:
// the request then goes on as before; the caller logs it.
func fullDuplex(w http.ResponseWriter) error {
	return http.NewResponseController(w).EnableFullDuplex()
}
