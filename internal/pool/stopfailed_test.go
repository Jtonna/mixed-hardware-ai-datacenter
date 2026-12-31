package pool

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

// noStops loses every stop call on its way to the agent.
type noStops struct{ next http.RoundTripper }

func (n noStops) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodDelete {
		return nil, errors.New("connection reset")
	}
	return n.next.RoundTrip(r)
}

// A serving role that never gets ready is told to stop at its ready timeout.
// When that one call is lost its lease must run out: it is not renewed any
// more, so the agent ends the process, and the end is reported.
func TestGenericLaunch_LostStopEndsTheLeaseRenewals(t *testing.T) {
	r := newRig(t)
	r.p.o.HTTP = &http.Client{Transport: noStops{r.p.o.HTTP.Transport}}
	a := r.agent(1, func(a *fakeagent.Agent) {
		a.Capabilities, a.ReadyAfter = []string{agentproto.CapGenericLaunch}, time.Minute
	})
	r.waitNode(a.ID)
	ch, err := r.p.StartGeneric(context.Background(), scheduler.GenericLaunchSpec{IID: 41, Profile: "m-a", Label: "m-a", Node: core.NodeID(a.ID), Role: "serve",
		Spec: agentproto.GenericSpec{Engine: "fake", Build: "b1", Runtime: agentproto.RuntimeProgram, Program: "serve", APIKey: testHostKey, Port: r.workerPort}})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, func() bool { return a.Leases() >= 2 }, "lease renewed while it loads")

	ch.Stop(instance.StopGraceful)
	eventually(t, 5*time.Second, func() bool { return strings.Contains(r.logs.String(), "stopping host launch failed") }, "the stop call failed")
	time.Sleep(200 * time.Millisecond) // a renewal under way
	n := a.Leases()
	time.Sleep(time.Second) // ten renewals
	if got := a.Leases(); got != n {
		t.Errorf("lease renewed %d more times after the lost stop: the launch would never end", got-n)
	}
	// until the agent reports the end the role counts as running
	select {
	case st := <-ch.Exited():
		t.Fatalf("reported as ended before the agent said so: %+v", st)
	default:
	}
	if n := len(r.p.HeldLaunches()); n != 1 {
		t.Fatalf("%d launches held in the gap, want 1", n)
	}
	a.ExitLaunch(agentproto.ExitLeaseExpired, "")
	if st := waitExit(t, ch); !strings.HasPrefix(st.Reason, agentproto.ExitLeaseExpired) {
		t.Fatalf("%+v", st)
	}
	eventually(t, 5*time.Second, func() bool { return len(r.p.HeldLaunches()) == 0 }, "launch let go")
}
