package gguf

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// CheckHeader reads the header and the tensor list of the GGUF file at path
// within bounds: at most maxBytes are read, and a file that lists more than
// maxTensors tensors is refused before its list is read. It returns the
// bytes read. A caller that must not trust a file (a probe tool) calls it
// before ReadMeta and ReadTensors, which read the same bytes again; their
// own limits are per value, not over the whole header. Errors name the file
// without its folder.
func CheckHeader(path string, maxBytes int64, maxTensors uint64) (int64, error) {
	name := filepath.Base(path)
	st, err := os.Stat(path) // before the open: opening a pipe would wait
	if err != nil {
		return 0, fmt.Errorf("gguf: %s: cannot be read", name)
	}
	if !st.Mode().IsRegular() {
		return 0, fmt.Errorf("gguf: %s: not a regular file", name)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("gguf: %s: cannot be opened", name)
	}
	defer f.Close()
	lr := &io.LimitedReader{R: f, N: maxBytes}
	fail := func(err error) (int64, error) {
		if lr.N <= 0 {
			err = fmt.Errorf("the header is longer than %d bytes", maxBytes)
		}
		return 0, fmt.Errorf("gguf: %s: %w", name, err)
	}
	m, err := Read(lr)
	if err != nil {
		return fail(err)
	}
	if m.TensorCount > maxTensors {
		return fail(fmt.Errorf("tensor count %d exceeds %d", m.TensorCount, maxTensors))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	lr.N = maxBytes
	if _, err := readTensors(lr, st.Size()); err != nil {
		return fail(err)
	}
	return maxBytes - lr.N, nil
}
