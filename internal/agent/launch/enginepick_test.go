package launch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// A port a launch exited on is passed over for enginePortRest; when every
// free port was left that recently, the one left longest ago is taken.
func TestPickEnginePortRests(t *testing.T) {
	g := newGeneric(t, true)
	g.cfg.EnginePortMin, g.cfg.EnginePortMax = 50100, 50102
	busy := map[int]bool{}
	g.portBusy = func(addr string, port int) error {
		if busy[port] {
			return errors.New("address already in use")
		}
		return nil
	}
	g.m = g.newManager(g.ctr)
	want := func(what string, port int) {
		t.Helper()
		if got := g.m.pickEnginePort(false); got != port {
			t.Fatalf("%s: port %d, want %d", what, got, port)
		}
	}
	left := func(port int) {
		g.m.mu.Lock()
		g.m.freed[port] = g.clock.Now()
		g.m.mu.Unlock()
	}
	want("nothing left yet", 50100)
	left(50100)
	want("the first was just left", 50101)
	g.clock.Advance(time.Second)
	left(50101)
	g.clock.Advance(time.Second)
	want("two left", 50102)
	left(50102)
	want("all recent: the oldest", 50100)
	busy[50100] = true
	want("all recent, the oldest taken", 50101)
	busy[50101], busy[50102] = true, true
	want("none free", 0)
	clear(busy)
	g.clock.Advance(enginePortRest - 3*time.Second) // 50100 left 89 s ago
	want("not rested yet: the oldest", 50100)
	left(50100)
	g.clock.Advance(2 * time.Second) // 50101 left 90 s ago
	want("rested", 50101)
	g.clock.Advance(enginePortRest)
	want("all rested", 50100)
}

// One launch after another: the second does not get the port the first had,
// and a restarted agent remembers the last launch's port only.
func TestEnginePortAfterExit(t *testing.T) {
	g := newGeneric(t, true)
	g.writeModel("m.gguf")
	g.run()
	launch := func(id string, port int) {
		t.Helper()
		st, ref := g.m.Start(context.Background(), engineReq(id))
		if ref != nil || st.Port != port {
			t.Fatalf("%s: port %d, want %d (%v)", id, st.Port, port, ref)
		}
	}
	end := func(id string) {
		t.Helper()
		if _, err := g.m.Stop(id, true); err != nil {
			t.Fatal(err)
		}
		g.waitState(agentproto.StateExited)
	}
	launch("ln-a", 50100)
	end("ln-a")
	launch("ln-b", 50101)
	end("ln-b")

	g.stop()
	g.m = g.newManager(g.ctr)
	if len(g.m.freed) != 0 {
		t.Fatalf("a new manager remembers %v", g.m.freed)
	}
	if err := g.m.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Only the last record is on disk: 50101 is known, 50100 is not.
	if _, known := g.m.freed[50101]; !known || len(g.m.freed) != 1 {
		t.Fatalf("after a restart: %v", g.m.freed)
	}
	if got := g.m.pickEnginePort(false); got != 50100 {
		t.Fatalf("after a restart: port %d", got)
	}
}
