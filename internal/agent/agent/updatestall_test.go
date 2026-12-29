package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The self-update runs on the registration path, before the heartbeats
// start: a download that stops sending must end after IdleTimeout, not after
// the client's 10 minute cap, which shows the node as lost meanwhile. Both
// the release answer and the binary are covered: a stall before the headers
// and one in the middle of the body.
func TestSelfUpdateStallEndsAfterTheIdleTimeout(t *testing.T) {
	body := []byte(strings.Repeat("A", 1<<20))
	for _, c := range []struct{ name, stallAt, want string }{
		{"release answer before the headers", "release", "release answer"},
		{"binary mid body", "binary", "download"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/pool/release" {
					if c.stallAt == "release" {
						<-r.Context().Done()
						return
					}
					fmt.Fprintf(w, `{"release":"0.1.9","agents":{"%s":{"path":"/bin/agent","sha256":"%s"}}}`, goosArch(), shaOf(body))
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				w.Write(body[:4096])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
			dir := t.TempDir()
			exe := filepath.Join(dir, "potluck-agent")
			os.WriteFile(exe, []byte("AGENT 0.1.9 BUILD 1"), 0o755)
			u := SelfUpdater{Base: srv.URL, HTTP: &http.Client{Timeout: 10 * time.Minute}, Exe: exe,
				AttemptPath: filepath.Join(dir, "attempt"), Restart: func(string) error { return nil },
				IdleTimeout: time.Second} // 1 s: a slow --cpus 2 scheduler hiccup must not look like a stall
			done := make(chan error, 1)
			go func() { done <- u.Refetch(context.Background(), "0.1.9", shaOf(body)) }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "stalled: nothing received for 1s") {
					t.Fatalf("err %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the self-update still waits 10 s into a 1s idle timeout: heartbeats are held meanwhile")
			}
			if _, err := os.Stat(exe + ".part"); err == nil {
				t.Error("a .part file is left")
			}
			if b, _ := os.ReadFile(exe); string(b) != "AGENT 0.1.9 BUILD 1" {
				t.Errorf("the binary changed: %q", b)
			}
		})
	}
}
