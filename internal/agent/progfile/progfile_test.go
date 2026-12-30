package progfile

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteSizesAndFlags(t *testing.T) {
	for _, n := range []int{0, 1, ChunkBytes - 1, ChunkBytes, ChunkBytes + 1, 2*ChunkBytes + 7} {
		p := filepath.Join(t.TempDir(), "prog")
		want := make([]byte, n)
		for i := range want {
			want[i] = byte(i * 7 >> 3)
		}
		f, err := Create(p, os.O_EXCL, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if m, err := io.Copy(f, bytes.NewReader(want)); err != nil || m != int64(n) {
			t.Fatalf("size %d: copied %d, %v", n, m, err)
		}
		if err := f.Finish(nil); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("size %d: read back %d bytes, %v", n, len(got), err)
		}
		if _, err := Create(p, os.O_EXCL, 0o644); !os.IsExist(err) {
			t.Fatalf("O_EXCL on an existing file: %v", err)
		}
		if _, err := Create(p, os.O_TRUNC, 0o644); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(p); err != nil || fi.Size() != 0 {
			t.Fatalf("O_TRUNC left %v, %v", fi, err)
		}
	}
}

// A file that goes away during the download is an error, not a short file.
func TestFailedPieceIsReported(t *testing.T) {
	p := filepath.Join(t.TempDir(), "prog")
	f, err := Create(p, os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, ChunkBytes)); !os.IsNotExist(err) {
		t.Fatalf("write: %v", err)
	}
	if err := f.Finish(nil); !os.IsNotExist(err) {
		t.Fatalf("finish: %v", err)
	}
}

// After a failed download the buffered rest is dropped.
func TestFinishAfterAFailedDownloadWritesNothing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "prog")
	f, err := Create(p, os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, ChunkBytes+100)); err != nil {
		t.Fatal(err)
	}
	if err := f.Finish(io.ErrUnexpectedEOF); err != io.ErrUnexpectedEOF {
		t.Fatalf("finish: %v", err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() != ChunkBytes {
		t.Fatalf("%v, %v; want the first piece only", fi, err)
	}
}
