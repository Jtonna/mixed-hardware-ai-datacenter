package logrelay

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/logschema"
)

// Masking a node's lines before they are stored.
//
// An agent's own log and its launches' output can quote a launch's
// environment (a failed systemd-run quotes every argument), and a script's
// serving role carries other roles' keys there. Options.Mask hands the
// relay a function that masks them; the relay knows nothing of what it
// masks. With a mask in force the body of a node's batch is decoded (gzip
// or plain), masked one complete line at a time (a line is held until its
// newline or the end of the body, so a key is never split between two
// reads), and sent on uncompressed. Without one it is streamed as it is.

// MaxMaskedLineBytes is the longest line the relay masks; a longer line
// (no newline within it) makes the batch too large while a mask is in
// force, so nothing is sent unmasked.
const MaxMaskedLineBytes = 1 << 20

// MaxMaskedBodyBytes caps a masked batch once decoded (a gzip body can
// grow): beyond it the batch is too large.
const MaxMaskedBodyBytes = 8 * MaxBodyBytes

// hideAgentLines is mask (nil: none) followed by logschema.HideLine on each
// line. Agents hide commands and addresses in their own log themselves; those
// of earlier releases do not. Only their own log is filtered: a launch's
// output and the machine's journal are passed on as they were written.
func hideAgentLines(mask func(string) string) func(string) string {
	return func(s string) string {
		if mask != nil {
			s = mask(s)
		}
		var b strings.Builder
		for l := range strings.Lines(s) {
			text := strings.TrimRight(l, "\r\n")
			b.WriteString(logschema.HideLine(text))
			b.WriteString(l[len(text):])
		}
		return b.String()
	}
}

var errBadGzip = errors.New("logrelay: the gzip body could not be decoded")

// maskBody reads src (body, gzip when gz), and gives its lines masked.
type maskBody struct {
	body *limitBody
	gz   bool
	src  io.Reader // body, or its gzip reader once opened
	mask func(string) string
	line []byte // the unterminated tail read so far
	out  []byte // masked bytes not yet read
	n    int64  // decoded bytes so far
	done bool
	err  error
}

func newMaskBody(body *limitBody, gz bool, mask func(string) string) *maskBody {
	return &maskBody{body: body, gz: gz, mask: mask}
}

func (m *maskBody) Read(p []byte) (int, error) {
	for len(m.out) == 0 {
		if m.err != nil {
			return 0, m.err
		}
		if m.done {
			return 0, io.EOF
		}
		m.fill()
	}
	n := copy(p, m.out)
	m.out = m.out[n:]
	return n, nil
}

func (m *maskBody) fill() {
	if m.src == nil {
		m.src = m.body
		if m.gz {
			zr, err := gzip.NewReader(m.body)
			if err != nil {
				m.fail(err)
				return
			}
			m.src = zr
		}
	}
	var buf [32 << 10]byte
	n, err := m.src.Read(buf[:])
	if n > 0 {
		m.n += int64(n)
		if m.n > MaxMaskedBodyBytes {
			m.body.tooLarge.Store(true)
			m.err = errTooLarge
			return
		}
		m.line = append(m.line, buf[:n]...)
		if i := bytes.LastIndexByte(m.line, '\n'); i >= 0 {
			m.out = append(m.out, m.mask(string(m.line[:i+1]))...)
			m.line = append(m.line[:0], m.line[i+1:]...)
		}
		if len(m.line) > MaxMaskedLineBytes {
			m.body.tooLarge.Store(true)
			m.err = errTooLarge
			return
		}
	}
	switch {
	case err == io.EOF:
		if len(m.line) > 0 {
			m.out = append(m.out, m.mask(string(m.line))...)
			m.line = nil
		}
		m.done = true
	case err != nil:
		m.fail(err)
	}
}

// fail ends the body with err; a gzip error is the sender's.
func (m *maskBody) fail(err error) {
	if !errors.Is(err, errTooLarge) && !m.body.tooLarge.Load() && !m.body.failed.Load() {
		m.body.badGzip.Store(true)
		err = errBadGzip
	}
	m.err = err
}

func (m *maskBody) Close() error { return nil }
