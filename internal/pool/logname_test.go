package pool

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// copyNamed copies one launch log of a node registered as name into a log
// folder below root, and returns the files written anywhere below root.
func copyNamed(t *testing.T, root, name, node string, host bool) []string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("line\n")) }))
	defer srv.Close()
	dir := filepath.Join(root, "a", "b", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := &Pool{o: Options{LogDir: dir, HTTP: srv.Client()}, log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	l := &launch{p: p, id: "ln-1-2-3", name: name, node: core.NodeID(node), base: srv.URL}
	if host {
		l.feed = func([]byte) {}
	}
	p.copyLogFinal(context.Background(), l, true)
	var files []string
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

var safeLogFile = regexp.MustCompile(`^a/b/logs/(worker|host)-[a-z0-9._-]+-ln-1-2-3\.log$`)

// Log file names are built from a cleaned id and stay inside the log folder.
func TestLogFileName_CleanedAndInsideTheLogFolder(t *testing.T) {
	long := strings.Repeat("n", 300)
	for _, name := range []string{"../../x", "/x", "a/b", "..", "", "a\x00b", "a\nb", long, "A B", "...", "Node-A"} {
		for _, host := range []bool{false, true} {
			files := copyNamed(t, t.TempDir(), name, "02:00:00:00:00:01", host)
			if len(files) != 1 || !safeLogFile.MatchString(files[0]) || strings.Contains(files[0], "..") {
				t.Fatalf("name %q (host %v): files %q", name, host, files)
			}
			if base := filepath.Base(files[0]); len(base) > 120 {
				t.Fatalf("name %q: %d bytes long: %s", name, len(base), base)
			}
		}
	}
}

// An empty or all-unsafe name falls back to the node's id, cleaned.
func TestLogFileName_FallsBackToTheNodeID(t *testing.T) {
	for _, name := range []string{"", "..", "///", "\x00", "_", "-.-"} {
		files := copyNamed(t, t.TempDir(), name, "02:00:00:00:00:01", false)
		if len(files) != 1 || !strings.HasPrefix(files[0], "a/b/logs/worker-02_00_00_00_00_01-") {
			t.Fatalf("name %q: %q", name, files)
		}
	}
	// a node id that is unsafe too: a fixed token
	if files := copyNamed(t, t.TempDir(), "", "../..", false); len(files) != 1 || !strings.HasPrefix(files[0], "a/b/logs/worker-node-") {
		t.Fatalf("unsafe id: %q", files)
	}
}

// Two names that clean to the same text get different file names.
func TestLogFileName_CollidingNamesStayDistinct(t *testing.T) {
	seen := map[string]string{}
	for _, name := range []string{"a/b", "a\\b", "a b", "a_b", "A_B", "a:b"} {
		f := logFileID(name, "02:00:00:00:00:01")
		if other, ok := seen[f]; ok {
			t.Fatalf("%q and %q both give %q", name, other, f)
		}
		seen[f] = name
	}
}

// A name that is already clean keeps the file name it had before.
func TestLogFileName_CleanNameUnchanged(t *testing.T) {
	for _, h := range []struct {
		host bool
		want string
	}{{false, "a/b/logs/worker-node-1-ln-1-2-3.log"}, {true, "a/b/logs/host-node-1-ln-1-2-3.log"}} {
		if files := copyNamed(t, t.TempDir(), "node-1", "02:00:00:00:00:01", h.host); len(files) != 1 || files[0] != h.want {
			t.Fatalf("host %v: %q, want %s", h.host, files, h.want)
		}
	}
}

// The final path is checked to stay inside the log folder: a file name
// that would leave it is refused and logged, and nothing is written.
func TestLogFilePath_RefusedOutsideTheLogFolder(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"../x.log", "a/../../x.log", "/x.log", "sub/x.log", "..", "", ".", "x\x00.log", "a/./b.log"} {
		if p, ok := logFilePath(dir, f); ok {
			t.Fatalf("%q: allowed as %s", f, p)
		}
	}
	if p, ok := logFilePath(dir, "worker-n-ln-1.log"); !ok || p != filepath.Join(dir, "worker-n-ln-1.log") {
		t.Fatalf("a plain name: %s %v", p, ok)
	}
}

// The log file is opened 0600 and never through a link: a link planted in
// the log folder is refused and logged, its target is not written, and the
// launch goes on (its log is still read on and passed to a host).
func TestLaunchLog_PrivateAndNoLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes and links")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("line\n")) }))
	defer srv.Close()
	dir := t.TempDir()
	var logs bytes.Buffer
	p := &Pool{o: Options{LogDir: dir, HTTP: srv.Client()}, log: slog.New(slog.NewTextHandler(&logs, nil))}
	l := &launch{p: p, id: "ln-1-2-3", name: "node-1", node: core.NodeID("02:00:00:00:00:01"), base: srv.URL}
	p.copyLogFinal(context.Background(), l, true)
	if fi, err := os.Stat(filepath.Join(dir, "worker-node-1-ln-1-2-3.log")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("log file: %v %v", fi, err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(target, []byte("kept\n"), 0o644)
	var fed []byte
	l2 := &launch{p: p, id: "ln-1-2-4", name: "node-1", node: core.NodeID("02:00:00:00:00:01"), base: srv.URL, feed: func(b []byte) { fed = append(fed, b...) }}
	if err := os.Symlink(target, filepath.Join(dir, "host-node-1-ln-1-2-4.log")); err != nil {
		t.Fatal(err)
	}
	p.copyLogFinal(context.Background(), l2, true)
	if b, _ := os.ReadFile(target); string(b) != "kept\n" {
		t.Fatalf("the link's target was written: %q", b)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "launch log file cannot be opened") {
		t.Fatalf("no ERROR:\n%s", logs.String())
	}
	if string(fed) != "line\n" || l2.logOff != int64(len("line\n")) {
		t.Fatalf("the launch's log stopped: fed %q, offset %d", fed, l2.logOff)
	}
}
