package launch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ports"
)

// fromPort is a dialer whose connections have port as their source: what the
// kernel picks by chance once in some thousand connections, every time.
func fromPort(port int) net.Dialer {
	return net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}}
}

// An engine loads its model first and listens then. While it loads, the
// agent's readiness check must leave the port alone: here every connection
// it makes to the port is one to itself, which keeps the port from the
// engine for a minute.
func TestReadinessCheckLeavesThePortToTheEngine(t *testing.T) {
	port := ports.Free(t, "127.0.0.1")
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.env.cfg.BindAddr, g.env.cfg.EnginePortMin, g.env.cfg.EnginePortMax = "127.0.0.1", port, port
	g.m = g.newManager(g.ctr)
	g.m.deps.Sockets = osx.ProcNetSockets{}
	g.m.deps.PortFree = BindFree
	g.m.deps.HTTPHealthy = func(ctx context.Context, url, key string) bool {
		d := fromPort(port)
		if c, err := d.DialContext(ctx, "tcp", addr); err == nil {
			c.Close()
			return false
		}
		return HTTPHealthy(ctx, url, key) // the port is taken: the engine listens
	}
	g.run()
	st, ref := g.m.Start(context.Background(), engineReq("ln-late"))
	if ref != nil || st.Port != port {
		t.Fatalf("%+v %v", st, ref)
	}
	g.settle(20) // the model loads
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("failed to listen: the readiness check holds the engine's port: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
	go srv.Serve(l)
	defer srv.Close()
	g.waitState(agentproto.StateReady)
}

// A connection to itself is no listener, and closing it does not free the
// port: the reason the check must not be made too early.
func TestSelfConnectIsNotReady(t *testing.T) {
	port := ports.Free(t, "127.0.0.1")
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := BindFree("127.0.0.1", port); err != nil {
		t.Fatal(err)
	}
	c, err := dialOther(context.Background(), fromPort(port), "tcp", addr)
	if !errors.Is(err, errSelfConnect) || c != nil {
		t.Fatalf("want a refused connection to itself: %v %v", c, err)
	}
	if err := BindFree("127.0.0.1", port); err == nil {
		t.Fatal("the port is free right after a connection to itself was closed: the comment of dialOther is wrong on this kernel")
	}
	// With a listener both checks connect as before.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })}
	go srv.Serve(l)
	defer srv.Close()
	if err := ConnectClose(context.Background(), l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if !HTTPHealthy(context.Background(), "http://"+l.Addr().String()+"/health", "") {
		t.Fatal("a listening engine is healthy")
	}
}
