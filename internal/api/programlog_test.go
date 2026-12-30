package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Every program download is logged at its start and its end with the bytes,
// and one the client leaves early is logged as ended early with what was
// sent: the scheduler's own log tells a stalled download from a finished one.
func TestProgramDownloadsAreLogged(t *testing.T) {
	e, _, _ := agentsEnv(t)
	a := register(t, e, "02:00:00:00:00:01")
	var rpc agentproto.ProgramEntry
	for _, p := range a.Programs {
		if p.Name == "rpc-server" {
			rpc = p
		}
	}
	if b := body(t, e.get(rpc.Path)); b != "RPC-SERVER" {
		t.Fatalf("download %q", b)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.logs.String(), `msg="program download ended"`) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := e.logs.String()
	for _, want := range []string{
		`msg="program download started" release=0.1.0 platform=linux-amd64-vulkan file=rpc-server node=`,
		`bytes=10`,
		`msg="program download ended" release=0.1.0 platform=linux-amd64-vulkan file=rpc-server`,
		`bytes_sent=10 bytes=10 status=200`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log has no %q:\n%s", want, logs)
		}
	}

	if strings.Contains(logs, "from=") || strings.Contains(logs, "127.0.0.1:") {
		t.Fatalf("the lines name the node, not its address:\n%s", logs)
	}

	// A complete range answer (206), a HEAD, a 304 and a 416 are complete
	// answers, not early ends: they are logged as ended, with no WARN.
	addr := strings.TrimPrefix(e.front.URL, "http://")
	for _, c := range []struct{ name, req, want string }{
		{"range", "GET " + rpc.Path + " HTTP/1.1\r\nHost: x\r\nRange: bytes=0-3\r\nConnection: close\r\n\r\n", "bytes_sent=4 bytes=10 status=206"},
		{"head", "HEAD " + rpc.Path + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "bytes_sent=0 bytes=10 status=200"},
		// answers with no file body: not modified, and a range past the end
		{"not modified", "GET " + rpc.Path + " HTTP/1.1\r\nHost: x\r\nIf-None-Match: *\r\nConnection: close\r\n\r\n", "bytes=10 status=304"},
		{"range past the end", "GET " + rpc.Path + " HTTP/1.1\r\nHost: x\r\nRange: bytes=100-\r\nConnection: close\r\n\r\n", "bytes=10 status=416"},
	} {
		e.logs.mu.Lock()
		e.logs.b.Reset()
		e.logs.mu.Unlock()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte(c.req))
		io.ReadAll(conn) // the whole answer; the server closes
		conn.Close()
		deadline = time.Now().Add(5 * time.Second)
		for !strings.Contains(e.logs.String(), "program download ended") && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		logs := e.logs.String()
		if !strings.Contains(logs, `msg="program download ended" `) || !strings.Contains(logs, c.want) || strings.Contains(logs, "ended early") {
			t.Fatalf("%s: want an INFO \"program download ended\" with %q and no \"ended early\":\n%s", c.name, c.want, logs)
		}
	}

	// A client that leaves before the end is logged as ended early, with the
	// reason. The request's context is ended before the handler runs, so the
	// case is the same on every run.
	e.logs.mu.Lock()
	e.logs.b.Reset()
	e.logs.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, rpc.Path, nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.101:40000"
	e.front.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)
	if logs := e.logs.String(); !strings.Contains(logs, `level=WARN msg="program download ended early"`) || !strings.Contains(logs, "err=") {
		t.Fatalf("a client that left is not logged as ended early:\n%s", logs)
	}
}
