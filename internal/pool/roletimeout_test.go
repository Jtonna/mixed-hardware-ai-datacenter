package pool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

// A launch with its own StartTimeout (a script role's ready_timeout_s) is
// held to it in place of the load's: a slow launch with a longer one of its
// own is waited for, and one with a shorter one fails the load at its own
// limit.
func TestWorkerOwnStartTimeout(t *testing.T) {
	t.Run("a longer own limit is waited for", func(t *testing.T) {
		r := newRig(t)
		a1 := r.agent(1)
		a2 := r.agent(2, func(a *fakeagent.Agent) { a.ReadyAfter = 2500 * time.Millisecond })
		r.waitNode(a1.ID)
		r.waitNode(a2.ID)
		s := spec(3, a1, a2)
		s.StartTimeout = time.Second                 // the load's: a2 is later than this
		s.Workers[1].StartTimeout = 20 * time.Second // a2's own
		res := r.p.Launch(context.Background(), s, func(scheduler.WorkerReport) {})
		if res.Reason != "" {
			t.Fatalf("a2 was ready within its own limit: %+v", res)
		}
		r.p.Stop(3, nil)
		r.p.WaitStops(10 * time.Second)
	})
	t.Run("a shorter own limit fails the load first", func(t *testing.T) {
		r := newRig(t)
		a1 := r.agent(1, func(a *fakeagent.Agent) { a.ReadyAfter = time.Minute })
		a2 := r.agent(2)
		r.waitNode(a1.ID)
		r.waitNode(a2.ID)
		s := spec(4, a1, a2)
		s.StartTimeout = time.Minute
		s.Workers[0].StartTimeout = time.Second
		start := time.Now()
		res := r.p.Launch(context.Background(), s, func(scheduler.WorkerReport) {})
		if res.Reason != ReasonWorkerStartTimeout || res.Node != core.NodeID(a1.ID) || !strings.Contains(res.Message, "within 1s") {
			t.Fatalf("%+v", res)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Fatalf("took %v: the load's limit was used", d)
		}
		r.p.Stop(4, nil)
		r.p.WaitStops(10 * time.Second)
	})
	t.Run("a later launch with the shorter limit is the one named", func(t *testing.T) {
		r := newRig(t)
		a1 := r.agent(1, func(a *fakeagent.Agent) { a.ReadyAfter = time.Minute })
		a2 := r.agent(2, func(a *fakeagent.Agent) { a.ReadyAfter = time.Minute })
		a3 := r.agent(3, func(a *fakeagent.Agent) { a.ReadyAfter = time.Minute })
		r.waitNode(a1.ID)
		r.waitNode(a2.ID)
		r.waitNode(a3.ID)
		s := spec(5, a1, a2, a3)
		s.StartTimeout = time.Minute
		s.Workers[0].StartTimeout = 30 * time.Second
		s.Workers[2].StartTimeout = 2 * time.Second
		res := r.p.Launch(context.Background(), s, func(scheduler.WorkerReport) {})
		if res.Reason != ReasonWorkerStartTimeout || res.Node != core.NodeID(a3.ID) || !strings.Contains(res.Message, "within 2s") {
			t.Fatalf("%+v", res)
		}
		r.p.Stop(5, nil)
		r.p.WaitStops(10 * time.Second)
	})
}
