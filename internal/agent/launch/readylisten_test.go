package launch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The readiness check makes no connection while nothing listens on the
// launch's port: such a connection can get the port as its own source, and
// the engine then cannot listen on it once its model is loaded. With a
// listener the check is made and decides, as before.
func TestReadinessNeverDialsBeforeAListener(t *testing.T) {
	noHealth := func(id string) agentproto.LaunchRequest {
		r := engineReq(id)
		r.Generic.HealthPath = ""
		return r
	}
	for _, c := range []struct {
		name string
		req  agentproto.LaunchRequest
	}{
		{"engine with a health path", engineReq("ln-a")},
		{"engine without one", noHealth("ln-b")},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGeneric(t, true)
			g.writeModel("m.gguf")
			var dials atomic.Int64
			g.m.deps.Probe = func(context.Context, string) error { dials.Add(1); return nil }
			g.m.deps.HTTPHealthy = func(context.Context, string, string) bool { dials.Add(1); return true }
			g.run()
			req := c.req
			st, ref := g.m.Start(context.Background(), req)
			if ref != nil {
				t.Fatal(ref)
			}
			g.settle(20)
			if n := dials.Load(); n != 0 || g.m.State().State != agentproto.StateStarting {
				t.Fatalf("%d connections to port %d before anything listens on it, state %s", n, st.Port, g.m.State().State)
			}
			g.readyOn(st.Port)
			if dials.Load() == 0 {
				t.Fatal("ready without a check")
			}
		})
	}
}

type brokenSockets struct{ *fakeSockets }

func (brokenSockets) Listening(int) (bool, error) { return false, errors.New("no table") }

// A socket table that cannot be read never keeps a launch from ready.
func TestReadinessWithoutASocketTable(t *testing.T) {
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.m.deps.Sockets = brokenSockets{g.sockets}
	g.healthy = true
	g.run()
	if _, ref := g.m.Start(context.Background(), engineReq("ln-a")); ref != nil {
		t.Fatal(ref)
	}
	g.waitState(agentproto.StateReady)
}
