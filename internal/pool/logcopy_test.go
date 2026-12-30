package pool

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// logPart is one answer of a node's launch log endpoint.
type logPart struct {
	body    string
	next    int64  // agentproto.HeaderNextOffset
	dropped string // agentproto.HeaderDroppedBytes, "" for none
}

// logNode answers the launch log endpoint with parts in turn and records
// the offset of each read.
type logNode struct {
	mu    sync.Mutex
	parts []logPart
	since []string
}

func (n *logNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.since = append(n.since, r.URL.Query().Get("since"))
	if len(n.parts) == 0 {
		w.Header().Set(agentproto.HeaderNextOffset, "0")
		return
	}
	pt := n.parts[0]
	n.parts = n.parts[1:]
	w.Header().Set(agentproto.HeaderNextOffset, strconv.FormatInt(pt.next, 10))
	if pt.dropped != "" {
		w.Header().Set(agentproto.HeaderDroppedBytes, pt.dropped)
	}
	w.Write([]byte(pt.body))
}

// copyRig is a pool with a log folder and one launch whose node serves parts.
type copyRig struct {
	dir  string
	node *logNode
	p    *Pool
	l    *launch
	fed  []byte
}

func newCopyRig(t *testing.T, host bool, parts ...logPart) *copyRig {
	t.Helper()
	r := &copyRig{dir: t.TempDir(), node: &logNode{parts: parts}}
	srv := httptest.NewServer(r.node)
	t.Cleanup(srv.Close)
	r.p = &Pool{o: Options{LogDir: r.dir, HTTP: srv.Client()}, log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	r.l = &launch{p: r.p, id: "ln-1-2-3", name: "node-1", node: core.NodeID("02:00:00:00:00:01"), base: srv.URL}
	if host {
		r.l.feed = func(b []byte) { r.fed = append(r.fed, b...) }
	}
	return r
}

func (r *copyRig) copies(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.p.copyLog(context.Background(), r.l)
	}
}

func (r *copyRig) file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		t.Fatalf("log file %s: %v", name, err)
	}
	return string(b)
}

func wantSince(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("reads at %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("reads at %q, want %q", got, want)
		}
	}
}

// The copied log holds the launch's output in order, each read starting
// where the last one ended (see #77 for the file's name and mode).
func TestLaunchLogCopy_OutputInOrder(t *testing.T) {
	r := newCopyRig(t, false,
		logPart{body: "one\n", next: 4},
		logPart{body: "two\nthree\n", next: 14},
		logPart{body: "four", next: 18})
	r.copies(t, 3)
	if got := r.file(t, "worker-node-1-ln-1-2-3.log"); got != "one\ntwo\nthree\nfour" {
		t.Fatalf("copied log %q", got)
	}
	wantSince(t, r.node.since, "0", "4", "14")
	if r.l.logOff != 18 {
		t.Fatalf("offset %d, want 18", r.l.logOff)
	}
}

// When the node dropped bytes, the copy says how many, on its own line, at
// the place of the gap: after what came before it and before what follows.
func TestLaunchLogCopy_DroppedBytesNote(t *testing.T) {
	r := newCopyRig(t, false,
		logPart{body: "before\n", next: 7},
		logPart{body: "after\n", next: 1247, dropped: "1234"},
		logPart{body: "later\n", next: 1253})
	r.copies(t, 3)
	want := "before\n[potluck: 1234 bytes of the launch log were dropped on the node]\nafter\nlater\n"
	if got := r.file(t, "worker-node-1-ln-1-2-3.log"); got != want {
		t.Fatalf("copied log\n%q\nwant\n%q", got, want)
	}
	wantSince(t, r.node.since, "0", "7", "1247")
}

// An empty log writes no file and feeds a host nothing; the next read
// starts at the same place.
func TestLaunchLogCopy_EmptyLog(t *testing.T) {
	r := newCopyRig(t, true, logPart{body: "", next: 0}, logPart{body: "", next: 0})
	r.copies(t, 2)
	if ents, err := os.ReadDir(r.dir); err != nil || len(ents) != 0 {
		t.Fatalf("log folder: %v %v, want empty", ents, err)
	}
	if len(r.fed) != 0 {
		t.Fatalf("fed %q", r.fed)
	}
	wantSince(t, r.node.since, "0", "0")
}

// A host launch's copy is named host-<id>-<launch>.log, is 0600 (see #77)
// and holds what the host was fed, note included where bytes were dropped.
func TestLaunchLogCopy_HostFileNameAndMode(t *testing.T) {
	r := newCopyRig(t, true,
		logPart{body: "up\n", next: 3},
		logPart{body: "serving\n", next: 20, dropped: "9"})
	r.copies(t, 2)
	name := "host-node-1-ln-1-2-3.log"
	want := "up\n[potluck: 9 bytes of the launch log were dropped on the node]\nserving\n"
	if got := r.file(t, name); got != want {
		t.Fatalf("copied log %q, want %q", got, want)
	}
	if string(r.fed) != "up\nserving\n" {
		t.Fatalf("fed %q", r.fed)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(r.dir, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("log file mode: %v %v", fi, err)
		}
	}
	if ents, _ := os.ReadDir(r.dir); len(ents) != 1 {
		t.Fatalf("%d files, want 1", len(ents))
	}
}
