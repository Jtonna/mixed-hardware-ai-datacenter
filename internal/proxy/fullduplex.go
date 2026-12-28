package proxy

import "net/http"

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
// passed through as it arrives: the request's own body (/upstream with a
// body) or a multipart upload past its prefix (Options.PassThrough). A
// JSON body is replayed from memory and has nothing left to read. HTTP/2
// always works this way (the call is a no-op there). Deadlines are not
// touched.

// passesBodyThrough reports whether Forward sends the client's request body
// on as it arrives.
func passesBodyThrough(r *http.Request, o Options) bool {
	if o.Body != nil {
		return o.PassThrough
	}
	return r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0
}

// fullDuplex asks the server to leave the request body to the handler. It
// must run before the first write. A writer that cannot (a wrapper without
// Unwrap, a test recorder) returns an error that is http.ErrNotSupported:
// the request then goes on as before; the caller logs it.
func fullDuplex(w http.ResponseWriter) error {
	return http.NewResponseController(w).EnableFullDuplex()
}
