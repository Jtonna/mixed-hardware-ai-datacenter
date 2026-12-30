package progfile

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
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

// With an error Write returns the bytes of this call that reached the file,
// not those only collected.
func TestWriteCountsWhatReachedTheFile(t *testing.T) {
	for _, c := range []struct{ before, now, want int }{
		{0, ChunkBytes, 0},
		{100, ChunkBytes, 0},
		{0, 3 * ChunkBytes, 0},
	} {
		p := filepath.Join(t.TempDir(), "prog")
		f, err := Create(p, os.O_EXCL, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := f.Write(make([]byte, c.before)); n != c.before || err != nil {
			t.Fatal(n, err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if n, err := f.Write(make([]byte, c.now)); n != c.want || !os.IsNotExist(err) {
			t.Errorf("%d then %d bytes: Write returned %d, %v; want %d and the error", c.before, c.now, n, err, c.want)
		}
		if n, err := f.Write([]byte("more")); n != 0 || !os.IsNotExist(err) {
			t.Errorf("after the error: %d, %v", n, err)
		}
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

// Another writer of the same file is noticed at the next piece, or at the
// end when no piece is left, and nothing more is written.
func TestAnotherWriterFailsTheDownload(t *testing.T) {
	for _, c := range []struct {
		name        string
		before, add int // bytes written before the other writer comes, and after
		emptied     bool
	}{
		{"longer, before the first piece", 100, 0, false},
		{"longer, between pieces", ChunkBytes, ChunkBytes, false},
		{"longer, after the last whole piece", ChunkBytes, 0, false},
		{"emptied, between pieces", ChunkBytes, 5, true},
	} {
		p := filepath.Join(t.TempDir(), "prog")
		f, err := Create(p, os.O_EXCL, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(make([]byte, c.before)); err != nil {
			t.Fatal(err)
		}
		if c.emptied {
			err = os.Truncate(p, 0)
		} else {
			var o *os.File
			if o, err = os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0); err == nil {
				o.WriteString("other")
				err = o.Close()
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		was, _ := os.Stat(p)
		f.Write(make([]byte, c.add))
		if err := f.Finish(nil); err == nil || !strings.Contains(err.Error(), "something else changed it") {
			t.Errorf("%s: %v", c.name, err)
		}
		if fi, err := os.Stat(p); err != nil || fi.Size() != was.Size() {
			t.Errorf("%s: written on after the other writer: %v, %v", c.name, fi, err)
		}
	}
}
