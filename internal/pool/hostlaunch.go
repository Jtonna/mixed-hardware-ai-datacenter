package pool

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Serving launches: the launch of a script's serving role on a node
// (StartGeneric, generic.go). The pool sends it, renews its lease, reads its
// state and copies its log as for a helper role's launch, and hands the
// scheduler an instance.RemoteChild it drives from what the agent reports:
// the output, ready, and the exit. The launch is held in p.launches (so the
// heartbeat's launch_id is ours and a silent node keeps it until the lease
// ends) but is not one of byIID: the load's Stop, Exits and LoadDone are
// about the helper roles; the serving launch is the load's child.

// ReasonHostNodeLost is the exit reason of a serving launch whose node was
// lost: nobody could ask the node what happened.
const ReasonHostNodeLost = "node_lost"

// hostPollEvery is how often a serving launch's state is read while it loads,
// and after (a variable for the tests).
var hostPollEvery = [2]time.Duration{pollLoading, pollAfterLoad}

// hostRun is one serving launch and its child.
type hostRun struct {
	p  *Pool
	l  *launch
	ch *instance.RemoteChild
	// letGo: a stop was not confirmed. The lease is not renewed any more, so
	// the agent ends the launch when it runs out.
	letGo atomic.Bool
}

// renew renews the launch's lease unless the launch was let go.
func (h *hostRun) renew(ctx context.Context) {
	if !h.letGo.Load() {
		h.p.renew(ctx, h.l)
	}
}

// supervise renews the lease, reads the state and copies the log until the
// launch has exited (or its agent no longer has it); it then reports the
// exit to the child. Only this goroutine copies the log, so the child sees
// every byte once.
//
// Task pool.host_launch, policy restart (as pool.launch): its state is the
// agent's, so after a failure it renews the lease and reads the launch state
// at once; ready is kept across the restart so the child is told once. A
// failure inside l.mu or p.mu stops Potluck (supervise.Unlocked).
func (h *hostRun) supervise() {
	p, l := h.p, h.l
	ctx, cancel := context.WithCancel(context.Background())
	func() {
		l.mu.Lock()
		defer supervise.Unlocked("pool", l.mu.Unlock)
		l.cancel = cancel
	}()
	restarted, ready := false, false
	supervise.Go(ctx, supervise.Spec{Name: "pool.host_launch", Policy: supervise.Restart, Rebuild: func(any) { restarted = true },
		Done: func() { cancel(); close(l.done) }}, func(ctx context.Context) {
		if restarted {
			h.renew(ctx)
			p.poll(ctx, l)
		}
		lease := time.NewTicker(p.o.LeaseEvery)
		defer lease.Stop()
		logs := time.NewTicker(2 * time.Second)
		defer logs.Stop()
		every := hostPollEvery[0]
		if ready {
			every = hostPollEvery[1]
		}
		poll := time.NewTicker(every)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-h.ch.Done():
				return // finished by the stop path (a lost node)
			case <-lease.C:
				h.renew(ctx)
			case <-logs.C:
				p.copyLog(ctx, l)
			case <-l.changed:
			case <-poll.C:
				supervise.Point("pool.host_launch", l.id) // test hook, per host launch
				p.poll(ctx, l)
			}
			if ex := l.exitInfo(); ex != nil {
				p.copyLog(context.Background(), l)
				h.finish(ex, true)
				return
			}
			if !ready && l.stateName() == agentproto.StateReady {
				ready = true
				p.copyLog(ctx, l) // what it logged while loading is there by now
				h.ch.SetReady()
				poll.Reset(hostPollEvery[1])
			}
		}
	})
}

// finish reports the launch's end to the child and lets the launch go.
func (h *hostRun) finish(ex *agentproto.ExitInfo, confirmed bool) {
	if len(h.l.mask) > 0 { // a script instance's keys (scheduler.MaskKeys)
		cp := *ex
		cp.Reason, cp.Message = scheduler.MaskKeys(ex.Reason, h.l.mask), scheduler.MaskKeys(ex.Message, h.l.mask)
		cp.LogTail = make([]string, len(ex.LogTail))
		for i, l := range ex.LogTail {
			cp.LogTail[i] = scheduler.MaskKeys(l, h.l.mask)
		}
		ex = &cp
	}
	st := instance.ExitStatus{Code: -1, Reason: ex.Reason}
	if ex.Code != nil {
		st.Code = *ex.Code
	}
	if ex.Signal != nil {
		st.Signal = *ex.Signal
	}
	if ex.Message != "" {
		st.Reason += ": " + ex.Message
	}
	if len(h.ch.Tail(1)) == 0 && len(ex.LogTail) > 0 {
		h.ch.Feed([]byte(strings.Join(ex.LogTail, "\n") + "\n"))
	}
	h.l.log().Info("host launch ended", "launch", h.l.id, "node", h.l.node, "reason", ex.Reason, "message", ex.Message)
	h.ch.Finish(st)
	h.p.endHost(h.l, confirmed)
}

func (p *Pool) endHost(l *launch, confirmed bool) {
	p.mu.Lock()
	defer supervise.Unlocked("pool", p.unlock)
	p.endLaunchLocked(l, confirmed)
	p.publishLogSnapLocked()
}

// stop is the child's stop function (instance.RemoteChild runs it on its
// own goroutine, a graceful stop before a kill). A plain stop is DELETE; the
// supervisor then sees the exit. A kill is the forced DELETE and, when that
// does not end the launch within 5 s, /reset (agent contract 7.2). A lost
// node is not called: the launch ends with it (its lease runs out there).
func (h *hostRun) stop(mode instance.StopMode) {
	p, l := h.p, h.l
	if lost, why := p.hostNodeGone(l.node); lost {
		l.log().Info("host launch not stopped: its node is lost", "launch", l.id, "node", l.node)
		var cancel context.CancelFunc
		func() {
			l.mu.Lock()
			defer supervise.Unlocked("pool", l.mu.Unlock)
			cancel = l.cancel
		}()
		if cancel != nil {
			cancel()
			<-l.done
		}
		h.finish(&agentproto.ExitInfo{Reason: ReasonHostNodeLost, Message: why, LogTail: []string{}}, false)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	force := mode == instance.StopKill
	l.log().Info("stopping host launch", "launch", l.id, "node", l.node, "force", force)
	if err := p.deleteLaunch(ctx, l.base+agentproto.PathLaunch, l.id, force); err != nil {
		h.letGo.Store(true)
		l.log().Warn("stopping host launch failed; its lease ends it on the node", "launch", l.id, "node", l.node, "err", err)
	}
	if force && !p.forceTail(ctx, l.base, l.id, string(l.node)) {
		// Neither the forced stop nor the reset was confirmed: the
		// supervisor keeps reading; the lease ends the launch on the node.
		h.letGo.Store(true)
		l.log().Warn("forced stop of the host launch not confirmed; its lease ends it on the node", "launch", l.id, "node", l.node)
	}
	l.wake() // the supervisor reads the state now
}

// hostNodeGone reports whether the node of a host launch is lost or gone.
func (p *Pool) hostNodeGone(id core.NodeID) (bool, string) {
	p.mu.Lock()
	defer supervise.Unlocked("pool", p.unlock)
	a := p.agents[string(id)]
	switch {
	case a == nil || a.left:
		return true, "its agent left"
	case a.lost:
		return true, "no heartbeat from its agent"
	}
	return false, ""
}
