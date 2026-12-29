//go:build unix

package pool

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"golang.org/x/sys/unix"
)

// logRig copies the launch log of one launch named so that its file is
// dir/worker-node-1-<id>.log, and returns the pool's log.
type logRig struct {
	dir  string
	p    *Pool
	logs *bytes.Buffer
	srv  *httptest.Server
	now  time.Time
}

func newLogRig(t *testing.T) *logRig {
	t.Helper()
	r := &logRig{dir: t.TempDir(), logs: &bytes.Buffer{}, now: time.Unix(1000, 0)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("line\n")) }))
	t.Cleanup(r.srv.Close)
	r.p = &Pool{o: Options{LogDir: r.dir, HTTP: r.srv.Client(), Clock: func() time.Time { return r.now }}, log: slog.New(slog.NewTextHandler(r.logs, nil))}
	return r
}

func (r *logRig) copy(id string) *launch {
	l := &launch{p: r.p, id: id, name: "node-1", node: core.NodeID("02:00:00:00:00:01"), base: r.srv.URL}
	r.p.copyLogFinal(context.Background(), l, true)
	return l
}

func (r *logRig) file(id string) string { return filepath.Join(r.dir, "worker-node-1-"+id+".log") }

// A FIFO under the log file's name is refused at once: the copy, which
// runs in the launch's own loop, must not block on it.
func TestLaunchLog_FIFORefusedWithoutBlocking(t *testing.T) {
	r := newLogRig(t)
	if err := syscall.Mkfifo(r.file("ln-1"), 0o600); err != nil {
		t.Skip("no FIFO here:", err)
	}
	done := make(chan *launch, 1)
	go func() { done <- r.copy("ln-1") }()
	select {
	case l := <-done:
		if l.logOff != int64(len("line\n")) {
			t.Fatalf("the launch's log stopped: offset %d", l.logOff)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the copy blocked on a FIFO")
	}
	// with a reader on the FIFO the open succeeds: it is refused as not a regular file
	rd, err := os.OpenFile(r.file("ln-1"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	r.now = r.now.Add(time.Hour)
	r.logs.Reset()
	done2 := make(chan struct{})
	go func() { r.copy("ln-1"); close(done2) }()
	select {
	case <-done2:
	case <-time.After(5 * time.Second):
		t.Fatal("the copy blocked on a FIFO with a reader")
	}
	buf := make([]byte, 64)
	if n, _ := rd.Read(buf); n > 0 {
		t.Fatalf("written into a FIFO: %q", buf[:n])
	}
	if !strings.Contains(r.logs.String(), "not a regular file") {
		t.Fatalf("no refusal:\n%s", r.logs.String())
	}
}

// A hard link under the name is refused, its target unchanged.
func TestLaunchLog_HardLinkRefused(t *testing.T) {
	r := newLogRig(t)
	target := filepath.Join(r.dir, "outside")
	os.WriteFile(target, []byte("kept\n"), 0o600)
	if err := os.Link(target, r.file("ln-2")); err != nil {
		t.Skip("no hard link here:", err)
	}
	l := r.copy("ln-2")
	if b, _ := os.ReadFile(target); string(b) != "kept\n" {
		t.Fatalf("the hard link's target was written: %q", b)
	}
	if !strings.Contains(r.logs.String(), "level=ERROR") || !strings.Contains(r.logs.String(), "links") {
		t.Fatalf("no ERROR:\n%s", r.logs.String())
	}
	if l.logOff != int64(len("line\n")) {
		t.Fatalf("offset %d", l.logOff)
	}
}

// A directory under the name is refused.
func TestLaunchLog_DirectoryRefused(t *testing.T) {
	r := newLogRig(t)
	os.Mkdir(r.file("ln-3"), 0o700)
	r.copy("ln-3")
	if !strings.Contains(r.logs.String(), "launch log file cannot be opened") {
		t.Fatalf("no ERROR:\n%s", r.logs.String())
	}
}

// The same refusal is logged once per file per minute.
func TestLaunchLog_RepeatedErrorOncePerMinute(t *testing.T) {
	r := newLogRig(t)
	os.Mkdir(r.file("ln-4"), 0o700)
	for range 3 {
		r.copy("ln-4")
		r.now = r.now.Add(10 * time.Second)
	}
	if n := strings.Count(r.logs.String(), "level=ERROR"); n != 1 {
		t.Fatalf("%d ERROR lines in 30 s, want 1:\n%s", n, r.logs.String())
	}
	r.now = r.now.Add(time.Minute)
	r.copy("ln-4")
	if n := strings.Count(r.logs.String(), "level=ERROR"); n != 2 {
		t.Fatalf("%d ERROR lines after a minute, want 2", n)
	}
	// another file has its own minute
	os.Mkdir(r.file("ln-5"), 0o700)
	r.copy("ln-5")
	if n := strings.Count(r.logs.String(), "level=ERROR"); n != 3 {
		t.Fatalf("another file: %d ERROR lines, want 3", n)
	} // entries older than the minute are dropped: one file left
	r.now = r.now.Add(2 * time.Minute)
	os.Mkdir(r.file("ln-6"), 0o700)
	r.copy("ln-6")
	if n := len(r.p.logErrs.at); n != 1 {
		t.Fatalf("%d remembered files, want 1", n)
	}
}

// The file handed back is in blocking mode again (O_NONBLOCK only for the
// open).
func TestOpenLaunchLog_BlockingAfterTheOpen(t *testing.T) {
	f, err := openLaunchLog(filepath.Join(t.TempDir(), "x.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rc, _ := f.SyscallConn()
	var flags int
	rc.Control(func(fd uintptr) { flags, _ = unix.FcntlInt(fd, unix.F_GETFL, 0) })
	if flags&unix.O_NONBLOCK != 0 {
		t.Fatalf("flags %#x hold O_NONBLOCK", flags)
	}
}
