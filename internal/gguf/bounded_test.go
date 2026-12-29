package gguf_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ggufgen"
)

// CheckHeader accepts what ReadMeta and ReadTensors accept, within its
// bounds, and names a refused file without its folder.
func TestCheckHeader(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "m.gguf"), filepath.Join(dir, "bad.gguf")
	if err := ggufgen.Write(good, ggufgen.Spec{Tensors: []ggufgen.Tensor{{Name: "a", Bytes: 64}, {Name: "b", Bytes: 64}}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("not a gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := gguf.CheckHeader(good, 1<<20, 2); err != nil || n <= 0 {
		t.Fatalf("a good file: %d %v", n, err)
	}
	for _, tc := range []struct {
		path    string
		bytes   int64
		tensors uint64
		want    string
	}{
		{good, 1 << 20, 1, "tensor count 2 exceeds 1"},
		{good, 16, 2, "the header is longer than 16 bytes"},
		{bad, 1 << 20, 2, "bad magic"},
		{dir, 1 << 20, 2, "not a regular file"},
		{filepath.Join(dir, "none.gguf"), 1 << 20, 2, "cannot be read"},
	} {
		_, err := gguf.CheckHeader(tc.path, tc.bytes, tc.tensors)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), filepath.Dir(tc.path)) {
			t.Errorf("%s: %v, want %q and no folder", filepath.Base(tc.path), err, tc.want)
		}
	}
}
