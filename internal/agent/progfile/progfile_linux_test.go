package progfile

import (
	"os"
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
