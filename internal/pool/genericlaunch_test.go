package pool

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/fakeagent"
)

const testHostKey = "k0123456789abcdef0123456789abcde"

// servingAgent is a node whose agent takes generic launches.
func (r *rig) servingAgent(n int, mod ...func(*fakeagent.Agent)) *fakeagent.Agent {
	return r.agent(n, append([]func(*fakeagent.Agent){func(a *fakeagent.Agent) {
		a.Capabilities = []string{agentproto.CapGenericLaunch}
	}}, mod...)...)
}

func (r *rig) servingSpec(iid uint64, a *fakeagent.Agent) scheduler.GenericLaunchSpec {
	return scheduler.GenericLaunchSpec{IID: iid, Profile: "m", Label: "m", Node: core.NodeID(a.ID), Role: "serve", MinMemAvailableMiB: 2000,
		Spec: agentproto.GenericSpec{Engine: "fake", Build: "b1", Runtime: agentproto.RuntimeProgram, Program: "serve", APIKey: testHostKey, Port: r.workerPort}}
}

func waitExit(t *testing.T, ch instance.Child) instance.ExitStatus {
	t.Helper()
	select {
	case st := <-ch.Exited():
		return st
	case <-time.After(15 * time.Second):
		t.Fatal("the launch did not end")
	}
	return instance.ExitStatus{}
}

// startServing starts the launch and waits until the agent says it is ready.
func startServing(t *testing.T, r *rig, a *fakeagent.Agent, iid uint64) instance.Child {
	t.Helper()
	ch, err := r.p.StartGeneric(context.Background(), r.servingSpec(iid, a))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, func() bool { return a.LaunchState().State == agentproto.StateReady }, "launch ready")
	return ch
}

func TestGenericLaunchIsHeldAndStops(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 21)
	ls := a.Launches()
	if len(ls) != 1 || ls[0].Role != agentproto.RoleEngine || ls[0].Generic == nil || ls[0].Generic.APIKey != testHostKey || ls[0].MinMemAvailableMiB != 2000 {
		t.Fatalf("%+v", ls)
	}
	if rc, ok := ch.(*instance.RemoteChild); !ok || !rc.HealthWithKey {
		t.Fatal("a generic launch's health GET carries its key")
	}
	addr := instance.AddrOf(ch)
	if addr != net.JoinHostPort(a.Addr, strconv.Itoa(r.workerPort)) || instance.APIKeyOf(ch) != testHostKey || ch.PID() != 0 {
		t.Fatal(addr)
	}
	eventually(t, 5*time.Second, func() bool { return a.Leases() >= 2 }, "lease renewed")
	if got := r.unplaced(a.ID); got == scheduler.UnplacedOrphanLaunch {
		t.Fatal("a held launch is no orphan")
	}
	ch.Stop(instance.StopGraceful)
	st := waitExit(t, ch)
	if !st.Requested || !strings.HasPrefix(st.Reason, agentproto.ExitStopped) {
		t.Fatalf("%+v", st)
	}
	if a.Has("DELETE /launch/" + ls[0].LaunchID + "?force") {
		t.Fatal(a.Calls())
	}
	eventually(t, 5*time.Second, func() bool { return len(r.p.HeldLaunches()) == 0 }, "launch let go")
	// The port is closed with the launch.
	if c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("port still open")
	}
}

// Every line of the pool about a load's launch has the load's profile and
// trace key.
func TestGenericLaunchLinesHaveTheKey(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	spec := r.servingSpec(31, a)
	spec.InstanceKey = "in-1-31"
	ch, err := r.p.StartGeneric(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ch.Stop(instance.StopGraceful)
	waitExit(t, ch)
	id := a.Launches()[0].LaunchID
	n := 0
	for _, l := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(l, id) {
			n++
			if !strings.Contains(l, "profile=m ") || !strings.Contains(l, "instance_key=in-1-31 ") {
				t.Errorf("no key: %s", l)
			}
		}
	}
	if n < 3 {
		t.Errorf("%d lines name the launch, want sent, stopping and ended:\n%s", n, r.logs.String())
	}
}

func TestGenericLaunchForcedStop(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 22)
	id := a.LaunchState().LaunchID
	ch.Stop(instance.StopKill)
	st := waitExit(t, ch)
	if !st.Requested || !strings.HasPrefix(st.Reason, agentproto.ExitForced) || !a.Has("DELETE /launch/"+id+"?force=1") {
		t.Fatalf("%+v %v", st, a.Calls())
	}
}

// A forced stop the agent does not act on is followed by /reset.
func TestGenericLaunchForcedStopThenReset(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1, func(a *fakeagent.Agent) { a.IgnoreForce, a.IgnoreStop = true, true })
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 23)
	ch.Stop(instance.StopGraceful)
	ch.Stop(instance.StopKill)
	st := waitExit(t, ch)
	if !st.Requested || !a.Has("POST /reset") {
		t.Fatalf("%+v %v", st, a.Calls())
	}
}

// The process dies on the node (the watchdog): the child ends with the
// agent's reason, not as requested.
func TestGenericLaunchProcessDies(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 24)
	a.ExitLaunch(agentproto.ExitWatchdog, "MemAvailable 900 MiB fell below the watchdog floor")
	st := waitExit(t, ch)
	if st.Requested || !strings.HasPrefix(st.Reason, agentproto.ExitWatchdog+": MemAvailable 900") {
		t.Fatalf("%+v", st)
	}
	eventually(t, 5*time.Second, func() bool { return len(r.p.HeldLaunches()) == 0 }, "launch let go")
}

// The process exits before it is ready: WaitHealthy fails.
func TestGenericLaunchExitsWhileStarting(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1, func(a *fakeagent.Agent) { a.ReadyAfter = 3 * time.Second })
	r.waitNode(a.ID)
	ch, err := r.p.StartGeneric(context.Background(), r.servingSpec(25, a))
	if err != nil {
		t.Fatal(err)
	}
	a.ExitLaunch(agentproto.ExitStartFailed, "serve: unknown argument")
	if err := ch.WaitHealthy(context.Background()); !errors.Is(err, instance.ErrChildExited) || !strings.Contains(err.Error(), "unknown argument") {
		t.Fatal(err)
	}
}

// An agent that does not advertise generic launches is never sent one.
func TestGenericLaunchNeverSentToAnAgentWithoutTheCapability(t *testing.T) {
	r := newRig(t)
	a := r.agent(1)
	r.waitNode(a.ID)
	_, err := r.p.StartGeneric(context.Background(), r.servingSpec(26, a))
	if err == nil || !strings.Contains(err.Error(), agentproto.CapGenericLaunch) {
		t.Fatal(err)
	}
	if a.Has("POST /launch") || len(r.p.HeldLaunches()) != 0 {
		t.Fatal(a.Calls())
	}
}

// The node is lost: a stop is not sent to it; the child ends at once.
func TestGenericLaunchNodeLost(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 28)
	a.SetHeartbeats(false)
	time.Sleep(100 * time.Millisecond)
	r.clk.advance(21 * time.Second) // past the lease TTL (CR-6)
	r.p.CheckLost()
	if n, _ := r.node(a.ID); n.Online {
		t.Fatal("not lost")
	}
	ch.Stop(instance.StopKill)
	st := waitExit(t, ch)
	if !strings.HasPrefix(st.Reason, ReasonHostNodeLost) || a.Has("DELETE") {
		t.Fatalf("%+v %v", st, a.Calls())
	}
	eventually(t, 5*time.Second, func() bool { return len(r.p.HeldLaunches()) == 0 }, "launch let go")
}

// The scheduler restarts while a node serves: the new run does not hold the
// launch and stops it.
func TestGenericLaunchStoppedAfterASchedulerRestart(t *testing.T) {
	r := newRig(t)
	a := r.servingAgent(1)
	r.waitNode(a.ID)
	ch := startServing(t, r, a, 29)
	addr := instance.AddrOf(ch)
	old := r.p
	r.start()
	// The old run is gone: its supervisors stop with it.
	old.mu.Lock()
	for _, l := range old.launches {
		if l.cancel != nil {
			l.cancel()
		}
	}
	old.unlock()
	eventually(t, 10*time.Second, func() bool { return a.LaunchState().State == agentproto.StateExited }, "launch stopped by the new run")
	if st := a.LaunchState(); st.Exit == nil || st.Exit.Reason != agentproto.ExitStopped {
		t.Fatalf("%+v", st)
	}
	if c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("port still open")
	}
}

// S4-3 follow-up: a generic launch (a script's serving role) refused by the
// agent carries the reason word and the node too, so a reading_devices
// refusal (a device re-read, or the moment before a restart for an update)
// is planned again by childStarted, not a failed load.
func TestGenericLaunchRefusedCarriesTheReason(t *testing.T) {
	r := newRig(t)
	a := r.agent(1, func(a *fakeagent.Agent) {
		a.Capabilities = []string{agentproto.CapGenericLaunch}
		a.Refuse = func(agentproto.LaunchRequest) *agentproto.LaunchRefusal {
			return &agentproto.LaunchRefusal{Reason: agentproto.ReasonReadingDevices, Message: "the agent is restarting for an update; try again in a moment"}
		}
	})
	r.waitNode(a.ID)
	_, err := r.p.StartGeneric(context.Background(), scheduler.GenericLaunchSpec{IID: 31, Profile: "s", InstanceKey: "in-1-31", Label: "s", Node: core.NodeID(a.ID), Role: "serve",
		Spec: agentproto.GenericSpec{Engine: "fake", Build: "b1", Runtime: agentproto.RuntimeProgram, Program: "serve", APIKey: testHostKey}})
	for _, want := range []string{`level=WARN msg="load step" step=launch instance_key=in-1-31 profile=s outcome=refused `, " reason=reading_devices launch_id=ln-", " role=serve engine=fake build=b1"} {
		if !strings.Contains(r.logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, r.logs.String())
		}
	}
	var lr *scheduler.LaunchRefused
	if !errors.As(err, &lr) || lr.Reason != agentproto.ReasonReadingDevices || lr.Node != core.NodeID(a.ID) {
		t.Fatalf("%T %v", err, err)
	}
	if want := "the agent of " + a.Name + " refused the launch of fake/b1: reading_devices: the agent is restarting for an update; try again in a moment"; err.Error() != want {
		t.Fatalf("text %q\nwant %q", err.Error(), want)
	}
	if len(r.p.HeldLaunches()) != 0 {
		t.Fatal(r.p.HeldLaunches())
	}
}

// A launch call cut off by the scheduler's own end is cancelled, not a fault
// of the node; one that no agent answers is.
func TestLaunchStepOfACallCutOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if o, r := noAnswer(ctx); o != scheduler.StepFail || r != ReasonAgentUnreachable {
		t.Errorf("no answer: %s %s", o, r)
	}
	cancel()
	r := newRig(t)
	a := r.agent(1, func(a *fakeagent.Agent) { a.Capabilities = []string{agentproto.CapGenericLaunch} })
	r.waitNode(a.ID)
	if _, err := r.p.StartGeneric(ctx, scheduler.GenericLaunchSpec{IID: 32, Profile: "s", InstanceKey: "in-1-32", Label: "s", Node: core.NodeID(a.ID), Role: "serve",
		Spec: agentproto.GenericSpec{Engine: "fake", Build: "b1", Runtime: agentproto.RuntimeProgram, Program: "serve", APIKey: testHostKey}}); err == nil {
		t.Fatal("launched")
	}
	if want := "instance_key=in-1-32 profile=s outcome=cancelled "; !strings.Contains(r.logs.String(), want) || strings.Contains(r.logs.String(), "outcome=failed") {
		t.Errorf("want %q:\n%s", want, r.logs.String())
	}
}
