package instance

import (
	"bytes"
	"strings"
)

// maxLineBytes bounds one buffered output line; longer lines are cut.
const maxLineBytes = 16 << 10

// LineWriter is an io.Writer that splits a byte stream into lines (LF or
// CRLF) and passes each complete line to a callback. Partial lines are kept
// until completed; Close emits a trailing partial line. Lines longer than
// maxLineBytes are cut (the rest of the line is dropped). Use one LineWriter
// per stream; a LineWriter is not safe for concurrent Write calls, but
// several of them may share one callback if it is safe for concurrent use.
type LineWriter struct {
	emit    func(string)
	buf     []byte
	dropped bool // discarding the rest of an over-long line
	closed  bool
}

// NewLineWriter returns a LineWriter calling emit for each line.
func NewLineWriter(emit func(string)) *LineWriter { return &LineWriter{emit: emit} }

// Write implements io.Writer. It never fails.
func (w *LineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.append(p)
			break
		}
		w.append(p[:i])
		w.flushLine()
		p = p[i+1:]
	}
	return n, nil
}

// Close emits any partial last line. It is idempotent.
func (w *LineWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if len(w.buf) > 0 || w.dropped {
		w.flushLine()
	}
	return nil
}

func (w *LineWriter) append(b []byte) {
	if w.dropped {
		return
	}
	room := maxLineBytes - len(w.buf)
	if len(b) > room {
		b = b[:room]
		w.dropped = true
	}
	w.buf = append(w.buf, b...)
}

func (w *LineWriter) flushLine() {
	line := strings.TrimSuffix(string(w.buf), "\r")
	w.buf = w.buf[:0]
	w.dropped = false
	w.emit(line)
}
