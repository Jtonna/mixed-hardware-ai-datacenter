package proxy

import (
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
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

// endsWithTheAnswer makes the body passed through stop waiting for the
// client once the answer is over. With full duplex a client that stops
// sending part-way through its body still gets the whole answer, but the
// copy of its body to the upstream is left waiting in a read on the
// client's connection, and closing the request body (the reverse proxy
// does it when the answer has been copied) waits for that read: the
// handler, and the lease it holds, would wait until the client sent more
// or hung up. So the body Forward passes on is wrapped: closing it before
// the body has been read to its end first sets the connection's read
// deadline to now, which ends the waiting read. The connection is not
// reused then (the rest of that body is still on the wire). A body read
// to its end is closed as before, deadlines untouched.
func endsWithTheAnswer(w http.ResponseWriter, r *http.Request, o Options) (*http.Request, Options) {
	src := r.Body
	if o.Body != nil {
		src = o.Body
	}
	pb := &passBody{rc: src, interrupt: func() { http.NewResponseController(w).SetReadDeadline(time.Now()) }}
	r = r.WithContext(r.Context()) // a shallow copy: the caller's request keeps its body
	r.Body = pb                    // what the reverse proxy closes when the answer has been copied
	if o.Body != nil {
		o.Body = pb
	}
	return r, o
}

// passBody passes reads through and notes the end of the body.
type passBody struct {
	rc        io.ReadCloser
	interrupt func()
	ended     atomic.Bool
	once      sync.Once
	err       error
}

func (b *passBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err == io.EOF {
		b.ended.Store(true)
	}
	return n, err
}

func (b *passBody) Close() error {
	b.once.Do(func() {
		if !b.ended.Load() {
			b.interrupt()
		}
		b.err = b.rc.Close()
	})
	return b.err
}
