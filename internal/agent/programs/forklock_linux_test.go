package programs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/forkcheck"
)

// Other starts go on while a release program is fetched, and the program is
// not open for writing during the wait for the network.
func TestForksDuringADownload(t *testing.T) {
	prog := forkcheck.Program("ok")
	path, sum := newFakePotluck(t).add("prog", string(prog))
	var m *Manager
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forkcheck.ServeWithForks(t, w, prog, m.Dir())
	}))
	defer srv.Close()
	m = newMgr(t, srv.URL, 1<<40)
	if _, err := m.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(context.Background(), []agentproto.ProgramEntry{{Name: "prog", Path: path, SHA256: sum, Bytes: int64(len(prog))}}, nil); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(filepath.Join(m.Dir(), "prog")).Output(); err != nil || string(out) != "ok\n" {
		t.Fatalf("%q, %v", out, err)
	}
}
