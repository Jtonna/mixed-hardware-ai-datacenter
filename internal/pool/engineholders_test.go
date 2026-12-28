package pool

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

// TestEngineSetHolders: a node whose heartbeat lists the set holds it, live
// or lost; a node with no report yet and a machine of the previous run not
// back yet may hold it; a removed machine and another build do not count.
func TestEngineSetHolders(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	sets := []agentproto.EngineSet{{Engine: "toy", Build: "b1", Bytes: 10}, {Engine: "toy", Build: "b2", Bytes: 10}}
	a := r.agent(1, func(a *fakeagent.Agent) {
		a.EngineSets = func() []agentproto.EngineSet { mu.Lock(); defer mu.Unlock(); return slices.Clone(sets) }
	})
	r.waitNode(a.ID)
	eventually(t, 5*time.Second, func() bool { return len(r.p.EngineSetHolders("toy", "b1")) == 1 }, "node-1 reports toy/b1")
	if got := r.p.EngineSetHolders("toy", "b1"); got[0] != "node node-1 (holds the set)" {
		t.Fatalf("%q", got)
	}
	if got := r.p.EngineSetHolders("toy", "b9"); len(got) != 0 {
		t.Fatalf("another build: %q", got)
	}

	// the agent drops b1 (its eviction): the next heartbeat says so
	mu.Lock()
	sets = sets[1:]
	mu.Unlock()
	eventually(t, 5*time.Second, func() bool { return len(r.p.EngineSetHolders("toy", "b1")) == 0 }, "node-1 drops toy/b1")

	// offline: its last report still counts
	a.Close()
	r.clk.advance(LostAfter + time.Second)
	r.p.CheckLost()
	got := r.p.EngineSetHolders("toy", "b2")
	if len(got) != 1 || !strings.HasPrefix(got[0], "node node-1 (offline since ") || !strings.HasSuffix(got[0], "its last report lists the set)") {
		t.Fatalf("lost: %q", got)
	}

	// registered, no heartbeat yet: not known, counts for every build
	if ans := r.p.Register(regReq("02:00:00:00:00:07")); !ans.Accepted {
		t.Fatalf("register: %+v", ans)
	}
	if got := r.p.EngineSetHolders("toy", "b9"); len(got) != 1 || got[0] != "node n (registered, no report yet: what it holds is not known)" {
		t.Fatalf("no report: %q", got)
	}

	// a machine of the previous run that is not back: not known; removed: gone
	r.p.SetKnown([]KnownNode{{ID: "02:00:00:00:00:09", Name: "node-9", LastSeen: r.clk.now().Add(-time.Hour)}})
	got = r.p.EngineSetHolders("toy", "b9")
	if !slices.Contains(got, "node node-9 (not back since the restart: what it holds is not known)") {
		t.Fatalf("known: %q", got)
	}
	for _, id := range []string{"02:00:00:00:00:09", "02:00:00:00:00:07", a.ID} {
		if err := r.p.Remove(context.Background(), id); err != nil {
			t.Fatalf("remove %s: %v", id, err)
		}
	}
	if got := r.p.EngineSetHolders("toy", "b2"); len(got) != 0 {
		t.Fatalf("after removal: %q", got)
	}
}
