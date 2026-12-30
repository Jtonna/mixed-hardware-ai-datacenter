package programs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stallServer answers every request with the full Content-Length, sends
// first bytes of the body (or, with headersFirst false, nothing at all, not
// even the headers) and then sends nothing more until the request ends.
func stallServer(t *testing.T, body []byte, first int, headersFirst bool) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if headersFirst {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body[:first])
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv, &hits
}

func syncBounded(t *testing.T, m *Manager, entries []entry, limit time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- m.Sync(context.Background(), entries, nil) }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("Sync still waiting after %s on a program server that sends nothing: programs_ready false and programs_error %v, with no end in sight", limit, m.Error())
		return nil
	}
}

// A program server that stops sending (half way through the body, or before
// the headers): each attempt fails after IdleTimeout, every failed attempt
// shows in programs_error at once, and the last one ends the Sync with it.
func TestStalledDownloadFailsEachAttemptAndSaysSo(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 1<<20)
	sum := sha256.Sum256(body)
	for _, c := range []struct {
		name         string
		headersFirst bool
	}{{"stalls mid body", true}, {"stalls before the headers", false}} {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := stallServer(t, body, 4096, c.headersFirst)
			m := New(Config{Root: filepath.Join(t.TempDir(), "programs"), Release: "0.1.0", BaseURL: srv.URL,
				Retries: 2, RetryWait: 300 * time.Millisecond, IdleTimeout: 300 * time.Millisecond})
			m.Prepare()
			entries := []entry{{Name: "llama-server", Path: "/p/llama-server", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}}
			sawAttemptError := make(chan string, 1)
			go func() {
				for i := 0; i < 400; i++ {
					if e := m.Error(); e != nil && strings.Contains(*e, "attempt 1 of 2 failed") {
						sawAttemptError <- *e
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				close(sawAttemptError)
			}()
			err := syncBounded(t, m, entries, 10*time.Second)
			if err == nil || !strings.Contains(err.Error(), "stalled: nothing received for 300ms") {
				t.Fatalf("Sync: %v", err)
			}
			if e := m.Error(); e == nil || !strings.Contains(*e, "failed 2 times") || !strings.Contains(*e, "stalled") {
				t.Fatalf("programs_error after the last attempt: %v", e)
			}
			if got := hits.Load(); got != 2 {
				t.Errorf("attempts %d, want 2", got)
			}
			if e, ok := <-sawAttemptError; !ok || !strings.Contains(e, "trying again") {
				t.Errorf("the first failed attempt was not in programs_error while the second ran (%q)", e)
			}
			if m.Ready() || m.Status() != "" {
				t.Errorf("ready %v, status %q", m.Ready(), m.Status())
			}
		})
	}
}

// While a download runs, Status names the file, the MiB received and the
// attempt; once the set is verified it is empty.
func TestStatusShowsTheDownload(t *testing.T) {
	body := bytes.Repeat([]byte("y"), 3<<20)
	sum := sha256.Sum256(body)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body[:2<<20])
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Write(body[2<<20:])
	}))
	defer srv.Close()
	m := New(Config{Root: filepath.Join(t.TempDir(), "programs"), Release: "0.1.0", BaseURL: srv.URL, RetryWait: 1, IdleTimeout: 10 * time.Second})
	m.Prepare()
	entries := []entry{{Name: "llama-server", Path: "/p/llama-server", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}}
	done := make(chan error, 1)
	go func() { done <- m.Sync(context.Background(), entries, nil) }()
	want := "downloading llama-server (file 1 of 1): 2 of 3 MiB, attempt 1 of 3"
	deadline := time.Now().Add(10 * time.Second)
	for m.Status() != want {
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("status %q, want %q", m.Status(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	if err := <-done; err != nil || !m.Ready() || m.Status() != "" || m.Error() != nil {
		t.Fatalf("after the download: err %v, ready %v, status %q, error %v", err, m.Ready(), m.Status(), m.Error())
	}
}

// A retry that works clears its own attempt message: while the next file
// downloads, programs_error no longer names an attempt that is over.
func TestRetryThatWorksClearsItsMessage(t *testing.T) {
	a := bytes.Repeat([]byte("a"), 1<<20)
	b := bytes.Repeat([]byte("b"), 1<<20)
	sa, sb := sha256.Sum256(a), sha256.Sum256(b)
	var aHits atomic.Int32
	releaseB := make(chan struct{})
	bStarted := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p/llama-server":
			w.Header().Set("Content-Length", strconv.Itoa(len(a)))
			if aHits.Add(1) == 1 {
				w.Write(a[:4096])
				w.(http.Flusher).Flush()
				<-r.Context().Done() // attempt 1 stalls
				return
			}
			w.Write(a)
		case "/p/rpc-server":
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Write(b[:4096])
			w.(http.Flusher).Flush()
			select {
			case bStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseB:
			case <-r.Context().Done():
				return
			}
			w.Write(b[4096:])
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	m := New(Config{Root: filepath.Join(t.TempDir(), "programs"), Release: "0.1.0", BaseURL: srv.URL,
		Retries: 3, RetryWait: 50 * time.Millisecond, IdleTimeout: 300 * time.Millisecond})
	m.Prepare()
	entries := []entry{
		{Name: "llama-server", Path: "/p/llama-server", SHA256: hex.EncodeToString(sa[:]), Bytes: int64(len(a))},
		{Name: "rpc-server", Path: "/p/rpc-server", SHA256: hex.EncodeToString(sb[:]), Bytes: int64(len(b))},
	}
	done := make(chan error, 1)
	go func() { done <- m.Sync(context.Background(), entries, nil) }()
	select {
	case <-bStarted:
	case <-time.After(10 * time.Second):
		close(releaseB)
		t.Fatalf("rpc-server never started; programs_error %v", m.Error())
	}
	e := m.Error()
	close(releaseB)
	if e != nil {
		t.Errorf("programs_error while rpc-server downloads, after llama-server's retry worked: %q, want none", *e)
	}
	if err := <-done; err != nil || !m.Ready() || m.Error() != nil {
		t.Fatalf("after the downloads: err %v, ready %v, error %v", err, m.Ready(), m.Error())
	}
	if got := aHits.Load(); got != 2 {
		t.Errorf("llama-server attempts %d, want 2", got)
	}
}

// Between two attempts programs_status says the agent waits before the next
// one (not the last attempt's figures), and a total under 1 MiB reads
// "of 1 MiB", never "of 0 MiB": totals are rounded up, bytes received down.
func TestStatusDuringTheRetryWaitAndSmallTotals(t *testing.T) {
	body := bytes.Repeat([]byte("s"), 3000)
	sum := sha256.Sum256(body)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body)
	}))
	defer srv.Close()
	m := New(Config{Root: filepath.Join(t.TempDir(), "programs"), Release: "0.1.0", BaseURL: srv.URL,
		Retries: 2, RetryWait: 2 * time.Second, IdleTimeout: 10 * time.Second})
	m.Prepare()
	entries := []entry{{Name: "rpc-server", Path: "/p/rpc-server", SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(body))}}
	done := make(chan error, 1)
	go func() { done <- m.Sync(context.Background(), entries, nil) }()
	want := "waiting 2s before attempt 2 of 2 of rpc-server (file 1 of 1, 1 MiB)"
	deadline := time.Now().Add(5 * time.Second)
	for m.Status() != want {
		if time.Now().After(deadline) {
			t.Fatalf("status %q, want %q", m.Status(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := mibUp(1); got != 1 {
		t.Errorf("mibUp(1) = %d", got)
	}
	if got := mibUp(250 << 20); got != 250 {
		t.Errorf("mibUp(250 MiB) = %d", got)
	}
}
