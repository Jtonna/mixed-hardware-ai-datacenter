package api

import (
	"net"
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
		`msg="program download started" release=0.1.0 platform=linux-amd64-vulkan file=rpc-server`,
		`bytes=10`,
		`msg="program download ended" release=0.1.0 platform=linux-amd64-vulkan file=rpc-server`,
		`bytes_sent=10 bytes=10 status=200`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log has no %q:\n%s", want, logs)
		}
	}

	// A client that takes only part of the file (a range here, so the cut is
	// the same on every run) is logged as ended early.
	addr := strings.TrimPrefix(e.front.URL, "http://")
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte("GET " + rpc.Path + " HTTP/1.1\r\nHost: x\r\nRange: bytes=0-3\r\n\r\n"))
	buf := make([]byte, 1)
	c.Read(buf)
	c.Close()
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(e.logs.String(), `msg="program download ended early"`) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if logs := e.logs.String(); !strings.Contains(logs, `msg="program download ended early"`) || !strings.Contains(logs, "bytes_sent=4 bytes=10 status=206") {
		t.Fatalf("a partial download is not logged as ended early:\n%s", logs)
	}
}
