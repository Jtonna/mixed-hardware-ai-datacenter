package proxy

import (
	"bytes"
	"io"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// ApplyDefaults inserts a script plan's request defaults (wiremap.Defaults:
// reporting keys the body lacks, into a streamed JSON request; never a key
// the client set). Multipart bodies and bodies already rewritten are left
// as they are. It reports whether the body changed; call it before Body is
// read.
func (e *Extracted) ApplyDefaults(d *wiremap.Defaults) bool {
	if e.data == nil || e.rewrote {
		return false
	}
	out, ok := d.Apply(e.data)
	if !ok {
		return false
	}
	e.data, e.rewrote = out, true
	e.Body = io.NopCloser(bytes.NewReader(out))
	e.buffered = int64(len(out))
	return true
}
