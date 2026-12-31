package progfile

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The file is opened only under the lock: while a fork holds it, a write
// waits and the file does not grow.
func TestNoWriteDuringAFork(t *testing.T) {
	p := filepath.Join(t.TempDir(), "prog")
	f, err := Create(p, os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	syscall.ForkLock.Lock() // as a fork does
	done := make(chan error, 1)
	go func() {
		_, err := f.Write(make([]byte, ChunkBytes))
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	fi, serr := os.Stat(p)
	early := len(done)
	syscall.ForkLock.Unlock()
	if serr != nil || fi.Size() != 0 || early != 0 {
		t.Errorf("during a fork: %v, %v, writes returned %d", fi, serr, early)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The last full piece reaches the file only in part (a file size limit, as
// a full disk would do): Write returns the bytes of this call that did.
func TestWriteCountsAPartlyWrittenPiece(t *testing.T) {
	const limit = ChunkBytes + ChunkBytes/2
	if os.Getenv("PROGFILE_LIMIT_DIR") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWriteCountsAPartlyWrittenPiece$", "-test.v")
		cmd.Env = append(os.Environ(), "PROGFILE_LIMIT_DIR="+t.TempDir()) // the limit holds for a whole process
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: limit, Max: limit}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(os.Getenv("PROGFILE_LIMIT_DIR"), "prog")
	f, err := Create(p, os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.Write(make([]byte, 100)); n != 100 || err != nil {
		t.Fatal(n, err)
	}
	n, err := f.Write(make([]byte, 2*ChunkBytes))
	if n != limit-100 || !errors.Is(err, syscall.EFBIG) {
		t.Errorf("Write returned %d, %v; want %d and EFBIG", n, err, limit-100)
	}
	if err := f.Finish(nil); !errors.Is(err, syscall.EFBIG) {
		t.Errorf("Finish: %v", err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() != limit {
		t.Errorf("%v, %v", fi, err)
	}
}
