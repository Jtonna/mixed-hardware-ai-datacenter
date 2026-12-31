package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/forkcheck"
)

// Other starts go on while a new agent binary is fetched, and it is not open
// for writing during the wait for the network. It is started right after the
// download to ask its version, and a failed start is not tried again.
func TestForksDuringASelfUpdate(t *testing.T) {
	prog := forkcheck.Program("0.1.9")
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/pool/release" {
			fmt.Fprintf(w, `{"release":"0.1.9","agents":{"%s":{"path":"/bin/agent","sha256":"%s"}}}`, goosArch(), shaOf(prog))
			return
		}
		forkcheck.ServeWithForks(t, w, prog, dir)
	}))
	defer srv.Close()
	exe := filepath.Join(dir, "prog-agent")
	restarted := false
	u := SelfUpdater{Base: srv.URL, HTTP: srv.Client(), Exe: exe, AttemptPath: filepath.Join(dir, "attempt"),
		Version: ExecVersion, Restart: func(string) error { restarted = true; return nil }, IdleTimeout: time.Minute}
	if err := u.Update(context.Background(), "0.1.9"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(exe)
	if err != nil || fi.Mode().Perm() != 0o755 || fi.Size() != int64(len(prog)) || !restarted {
		t.Fatalf("%v, %v, restarted %v", fi, err, restarted)
	}
}
