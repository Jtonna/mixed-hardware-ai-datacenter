package programs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/progfile"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// A new registration cancels the running Sync and starts the next without
// waiting for it. These tests force the overlap at fixed points of the
// downloads, with a response body that calls back.

// hookBody calls onEnd when the download has read its last byte (before the
// reader learns of the end), or once at bytes have been read (at > 0).
type hookBody struct {
	io.ReadCloser
	at, n int
	onEnd func() error
}

func (b *hookBody) Read(p []byte) (int, error) {
	if b.at > 0 {
		if b.n >= b.at {
			return 0, b.onEnd()
		}
		p = p[:min(len(p), b.at-b.n)]
	}
	n, err := b.ReadCloser.Read(p)
	b.n += n
	if b.at == 0 && err == io.EOF {
		if herr := b.onEnd(); herr != nil {
			err = herr
		}
	}
	return n, err
}

type hookTransport func(path string, body io.ReadCloser) io.ReadCloser

func (h hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		resp.Body = h(r.URL.Path, resp.Body)
	}
	return resp, err
}

func overlapManager(t *testing.T, files map[string][]byte, h hookTransport) (*Manager, *atomic.Int64) {
	t.Helper()
	gets := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		w.Write(files[r.URL.Path])
	}))
	t.Cleanup(srv.Close)
	m := New(Config{Root: filepath.Join(t.TempDir(), "programs"), Release: "0.1.0", BaseURL: srv.URL, RetryWait: 1,
		Client: &http.Client{Transport: h, Timeout: time.Minute}, DiskFree: func(string) (uint64, error) { return 1 << 40, nil }})
	if _, err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	return m, gets
}

func progEntry(path string, body []byte) []agentproto.ProgramEntry {
	s := sha256.Sum256(body)
	return []agentproto.ProgramEntry{{Name: "prog", Path: path, SHA256: hex.EncodeToString(s[:]), Bytes: int64(len(body))}}
}

// onlyProg checks that the folder holds prog with want, or with want nil
// nothing at all: no part file is left either way.
func onlyProg(t *testing.T, m *Manager, want []byte) {
	t.Helper()
	ents, _ := os.ReadDir(m.Dir())
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	got, _ := os.ReadFile(filepath.Join(m.Dir(), "prog"))
	if want == nil && len(names) > 0 || want != nil && (len(names) != 1 || !bytes.Equal(got, want)) {
		t.Errorf("the folder holds %v, prog %d bytes; want %d bytes and nothing else", names, len(got), len(want))
	}
}

// A Sync cancelled when its download is complete and good does not install
// it, alone or after the next Sync has installed a newer program.
func TestCancelledSyncDoesNotInstall(t *testing.T) {
	older, newer := []byte(strings.Repeat("old ", 5000)), []byte(strings.Repeat("newer ", 5000))
	for _, replaced := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		var m *Manager
		m, _ = overlapManager(t, map[string][]byte{"/old": older, "/new": newer}, func(path string, b io.ReadCloser) io.ReadCloser {
			if path != "/old" {
				return b
			}
			return &hookBody{ReadCloser: b, onEnd: func() error {
				cancel()
				if replaced {
					if err := m.Sync(context.Background(), progEntry("/new", newer), nil); err != nil {
						t.Errorf("the next Sync: %v", err)
					}
				}
				return nil
			}}
		})
		if err := m.Sync(ctx, progEntry("/old", older), nil); err != context.Canceled {
			t.Errorf("replaced %v: the cancelled Sync returned %v", replaced, err)
		}
		if replaced {
			onlyProg(t, m, newer)
		} else {
			onlyProg(t, m, nil)
		}
	}
}

// A Sync cancelled in the middle of a download ends while the next one has
// its own nearly complete: that one is not disturbed (one GET, good bytes).
func TestCancelledDownloadLeavesTheNextAlone(t *testing.T) {
	body := []byte(strings.Repeat("0123456789abcdef", progfile.ChunkBytes/8)) // 2 pieces
	ctx, cancel := context.WithCancel(context.Background())
	nextAtEnd, oldEnded := make(chan struct{}), make(chan struct{})
	var m *Manager
	var gets *atomic.Int64
	next := make(chan error, 1)
	m, gets = overlapManager(t, map[string][]byte{"/old": body, "/new": body}, func(path string, b io.ReadCloser) io.ReadCloser {
		if path == "/old" { // one piece and a half, then cancelled
			return &hookBody{ReadCloser: b, at: progfile.ChunkBytes * 3 / 2, onEnd: func() error {
				cancel()
				go func() { next <- m.Sync(context.Background(), progEntry("/new", body), nil) }()
				<-nextAtEnd
				return ctx.Err()
			}}
		}
		first := gets.Load() == 2
		return &hookBody{ReadCloser: b, onEnd: func() error {
			if first {
				close(nextAtEnd)
				<-oldEnded
			}
			return nil
		}}
	})
	if err := m.Sync(ctx, progEntry("/old", body), nil); err != context.Canceled {
		t.Errorf("the cancelled Sync returned %v", err)
	}
	close(oldEnded)
	if err := <-next; err != nil {
		t.Errorf("the next Sync: %v", err)
	}
	if n := gets.Load(); n != 2 {
		t.Errorf("%d downloads, want 2: the next one was disturbed and tried again", n)
	}
	onlyProg(t, m, body)
}
