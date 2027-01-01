package scheduler

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// A whole load on two nodes, with a return to the queue: every step once a
// try, in order, one key; the requests are named; the unload says why.
func TestSteps_LoadWithAReturn(t *testing.T) {
	h := agentsPair(t)
	w := &waiter{profile: "m", reqID: 41, reply: make(chan answer, 2)}
	h.step(evAcquire{w: w})
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonModelSourceUnreachable, Message: "share probe failed"})
	h.advance(6 * time.Second)
	h.launched(readyIDs())
	h.healthy("m")
	h.release(h.granted(w))
	if err := h.c.unload("m", false); err != nil {
		t.Fatal(err)
	}
	h.step(evTick{})
	// after the return the script first names a node that is held for a moment
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepReturned, StepPlanned, StepPlanned, StepPlaced,
		StepHelpersReady, StepServerStarted, StepReady, StepStopping, StepUnloaded)
	h.mustStep("m", StepQueued, "request_id", 41)
	h.mustHaveAttrs(h.mustStep("m", StepPlanned, "outcome", StepOK), "roles", "script", "config_revision")
	h.mustStep("m", StepPlanned, "outcome", StepRefused, "reason", "script: not_now")
	h.mustStep("m", StepPlaced, "roles", 2, "request_ids", []int64{41}, "request_count", 1)
	h.mustStep("m", StepReturned, "phase", "workers", "node_id", "b", "outcome", StepRefused, "request_ids", []int64{41})
	h.mustStep("m", StepHelpersReady, "count", 0) // the fake reports no address
	h.mustStep("m", StepUnloaded, "why", "api", "outcome", StepOK, "requests_served", 1)
}

// A refused launch fails the load; the reason has the agent's word and the
// node's id, never its name.
func TestSteps_RefusedLaunch(t *testing.T) {
	h := agentsPair(t)
	h.view.modify("b", func(n *core.Node) { n.Hostname = "rack-seven" })
	h.viewChanged()
	h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonLowMemory, Message: "rack-seven has 900 MiB"})
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepFailed)
	f := h.mustStep("m", StepFailed, "phase", "workers", "node_id", "b", "outcome", StepFail)
	if f.Level != slog.LevelError || f.Attrs["reason"] != "worker launch on b: low_memory: b has 900 MiB" {
		t.Fatalf("%v %v", f.Level, f.Attrs)
	}
}

// An agent's text that quotes a launch key: the key is in no line.
func TestSteps_NoLaunchKey(t *testing.T) {
	h := agentsPair(t)
	h.request("m")
	key := h.lastLaunch().spec.Workers[0].Generic.APIKey
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonLowMemory, Message: "env KEY=" + key})
	if f := h.mustStep("m", StepFailed); len(key) < 16 || !strings.Contains(f.Attrs["reason"].(string), "KEY={key:") {
		t.Fatalf("%v", f.Attrs)
	}
	for _, r := range h.logs.all() {
		if strings.Contains(fmt.Sprint(r.Attrs), key) {
			t.Errorf("%s holds the key: %v", r.Msg, r.Attrs)
		}
	}
}

// A memory kill while loading and one while serving: the step names the node
// and the exit reason.
func TestSteps_MemoryKill(t *testing.T) {
	kill := &agentproto.ExitInfo{Reason: agentproto.ExitWatchdog, Message: "MemAvailable fell below 1000 MiB"}
	h := agentsPair(t)
	h.request("m")
	h.launched(readyIDs())
	h.step(evWorkerReport{r: WorkerReport{IID: h.inst("m").iid, Node: "b", Exit: kill}})
	h.step(evTick{})
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepHelpersReady, StepServerStarted, StepFailed, StepStopping, StepUnloaded)
	h.mustStep("m", StepFailed, "phase", "loading", "node_id", "b", "exit_reason", agentproto.ExitWatchdog)
	h.mustStep("m", StepUnloaded, "why", "load_failed", "outcome", StepOK)

	h = agentsPair(t)
	w := h.request("m")
	h.launched(readyIDs())
	h.healthy("m")
	h.granted(w)
	h.step(evWorkerReport{r: WorkerReport{IID: h.inst("m").iid, Node: "b", Exit: kill}})
	h.step(evTick{})
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepHelpersReady, StepServerStarted, StepReady, StepStopping, StepUnloaded)
	if u := h.mustStep("m", StepUnloaded, "why", "worker_exited", "outcome", StepFail, "node_id", "b", "exit_reason", agentproto.ExitWatchdog); u.Level != slog.LevelError {
		t.Errorf("level %v", u.Level)
	}
}

// An eviction joins the two loads: the evicting step has the victim's key,
// the victim's unload the key it made room for.
func TestSteps_Eviction(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m1", 12000)
	h.placed("m2", 12000)
	h.release(h.ready("m1"))
	h.request("m2")
	h.advance(61 * time.Second)
	h.healthy("m2")
	h.wantSteps("m1", StepQueued, StepPlanned, StepPlaced, StepServerStarted, StepReady, StepStopping, StepUnloaded)
	k1, k2 := h.mustStep("m1", StepQueued).Attrs["instance_key"], h.mustStep("m2", StepQueued).Attrs["instance_key"]
	h.mustStep("m2", StepEvicting, "victims", []string{"m1"}, "victim_keys", []any{k1})
	h.mustStep("m1", StepUnloaded, "why", "evicted", "evicted_for", "m2", "evicted_for_key", k2)
	h.mustStep("m2", StepReady, "outcome", StepOK)
}

// A load stopped before its server ran still has an end, and a lost node
// sends the requests of a starting load back.
func TestSteps_EveryLoadEnds(t *testing.T) {
	h := agentsPair(t)
	h.request("m")
	if err := h.c.unload("m", true); err != nil {
		t.Fatal(err)
	}
	h.step(evTick{})
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepUnloaded)
	h.mustStep("m", StepUnloaded, "why", "api", "outcome", StepCancelled, "reason", "stopped while loading: api")

	h = agentsPair(t)
	h.request("m")
	h.launched(readyIDs())
	h.view.modify("a", func(n *core.Node) { n.Online = false })
	h.viewChanged()
	h.advance(31 * time.Second)
	h.mustStep("m", StepReturned, "phase", "loading", "node_id", "a", "outcome", StepFail)
	h.mustStep("m", StepUnloaded, "why", "node_loss", "outcome", StepOK)
}

// The end of an entry no load was started for: refused, cancelled, or its
// requests served by the loaded instance.
func TestSteps_Dropped(t *testing.T) {
	h := fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.holdScripts = true
	w := &waiter{profile: "m", reqID: 7, reply: make(chan answer, 2)}
	h.step(evAcquire{w: w})
	h.step(evCancel{w: w})
	h.wantSteps("m", StepQueued, StepDropped)
	if d := h.mustStep("m", StepDropped, "outcome", StepCancelled, "reason", "every client left", "request_ids", []int64{7}); d.Level != slog.LevelInfo {
		t.Errorf("level %v", d.Level)
	}

	h = fleetHarness(t).nodes(smallNode("a", 2, 15000))
	h.placed("m", 8000)
	h.holdScripts = true
	h.request("m")
	h.step(evShutdown{})
	h.mustStep("m", StepDropped, "outcome", StepCancelled, "reason", string(ReasonShuttingDown))
}

// What a script says and an error that quotes a command stay out of the log.
func TestSteps_NoScriptWordsAndNoCommands(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", `def plan(req, fleet):
    fail("planted-words")
`)
	h.request("s")
	h.wantSteps("s", StepQueued, StepPlanned, StepDropped)
	h.mustStep("s", StepPlanned, "outcome", StepRefused, "reason", "script: fail")
	h.mustStep("s", StepDropped, "outcome", StepRefused, "reason", "script refused: fail")

	h.scripted("s2", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.startFail = errors.New("exec: planted-command --key planted")
	h.request("s2")
	f := h.mustStep("s2", StepFailed, "reason", "the program could not be started", "phase", "launching", "node_id", "a")
	if ev := h.histTypes(history.TWorkerLaunchFailed); len(ev) != 1 || ev[0].InstanceKey != f.Attrs["instance_key"] ||
		ev[0].Data["reason"] != "start_failed" || strings.Contains(fmt.Sprint(ev[0]), "planted") {
		t.Errorf("events %+v", ev)
	}

	h.scripted("s3", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.startFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonLowMemory, Message: "900 MiB", Text: "refused"}
	h.request("s3")
	if ev := h.histTypes(history.TWorkerLaunchFailed); len(ev) != 2 || ev[1].Data["reason"] != agentproto.ReasonLowMemory || ev[1].Profile != "s3" {
		t.Errorf("events %+v", ev)
	}
	for _, r := range h.logs.all() {
		if s := fmt.Sprint(r.Msg, r.Attrs); strings.Contains(s, "planted") {
			t.Errorf("a line holds it: %s", s)
		}
	}
}

func TestStepReasonText(t *testing.T) {
	if got := replaceWord("node b on b-1, (b) and sub-b: b", "b", "id"); got != "node id on b-1, (id) and sub-b: id" {
		t.Errorf("%q", got)
	}
	var l capLog
	LogLoadStep(slog.New(&l), LoadStep{Step: StepFailed, Key: "k", Profile: "p", Outcome: StepFail, Took: 1500 * time.Millisecond,
		Reason: "at 192.0.2.7:80 " + strings.Repeat("é", 400)}, "node_id", "a")
	r := l.find(LoadStepMsg, "step", StepFailed, "took_s", 1.5, "node_id", "a")
	if len(r) != 1 {
		t.Fatalf("%+v", l.all())
	}
	if s := r[0].Attrs["reason"].(string); len([]rune(s)) != maxStepReason || strings.Contains(s, "192.0.2.7") {
		t.Errorf("%q", s)
	}
	if w := exitWord(instance.ExitStatus{Code: -1, Reason: "oom_kill: killed"}); w != "oom_kill" {
		t.Errorf("%q", w)
	}
}

// A refusal that sends the load back when every client has left: nothing goes
// back to the queue, so the load ends as failed.
func TestSteps_ReturnWithNoRequestLeft(t *testing.T) {
	h := agentsPair(t)
	w := h.request("m")
	h.step(evCancel{w: w})
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonModelSourceUnreachable, Message: "share probe failed"})
	h.wantSteps("m", StepQueued, StepPlanned, StepPlaced, StepFailed)
	h.mustStep("m", StepFailed, "outcome", StepFail, "node_id", "b",
		"reason", "a helper launch was refused: model_source_unreachable: share probe failed")
	h.noInst("m")
}

// A command profile has no script and no launch on a node: no planned and no
// launch step.
func TestSteps_CommandProfile(t *testing.T) {
	h := newHarness(t).nodes(hostNode(7000))
	h.command("c", 3000)
	h.release(h.ready("c"))
	if err := h.c.unload("c", false); err != nil {
		t.Fatal(err)
	}
	h.step(evTick{})
	h.wantSteps("c", StepQueued, StepPlaced, StepServerStarted, StepReady, StepStopping, StepUnloaded)
	h.mustHaveAttrs(h.mustStep("c", StepUnloaded, "outcome", StepOK, "why", "api"), "exit")

	h.command("d", 3000)
	h.settleAll()
	h.request("d")
	h.exit("d", 3)
	h.wantSteps("d", StepQueued, StepPlaced, StepServerStarted, StepFailed, StepUnloaded)
	h.mustStep("d", StepFailed, "phase", "loading", "exit_reason", "exit code 3")
	h.mustStep("d", StepUnloaded, "exit", "exit code 3")
}

// An agent's messages can quote a path of its machine or of a launch's
// argument, and the child log has one: no step holds them.
func TestSteps_NoPaths(t *testing.T) {
	const path = "/home/planted-user/x.bin"
	h := agentsPair(t)
	h.request("m")
	h.launched(WorkerResult{Node: "b", Reason: agentproto.ReasonFileOutsideSources, Message: `model path "` + path + `" is absolute`})
	h.mustStep("m", StepFailed, "reason", "worker launch on b: file_outside_sources")

	h = agentsPair(t)
	h.request("m")
	h.launched(readyIDs())
	h.step(evWorkerReport{r: WorkerReport{IID: h.inst("m").iid, Node: "b", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitFileLoadRequired, Message: "cannot read " + path}}})
	h.step(evTick{})
	h.mustStep("m", StepFailed, "exit_reason", agentproto.ExitFileLoadRequired, "reason", "worker on b exited: file_load_required")
	noPath(t, h)

	h, _ = scriptHarness(t)
	h.scripted("s", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.startFail = &LaunchRefused{Node: "a", Reason: agentproto.ReasonInvalidRequest, Message: "state dir: mkdir " + path, Text: "refused: " + path}
	h.request("s")
	h.mustStep("s", StepFailed, "reason", "the launch was refused: invalid_request")
	h.scripted("s2", scriptOn("a", "chat", 4000, 500, "on_demand"))
	h.request("s2")
	in := h.inst("s2")
	h.children[in.iid].logFile = path
	h.exitChild(in.iid, instance.ExitStatus{Code: 1, Reason: "start_failed: exec " + path})
	h.step(evTick{})
	h.mustStep("s2", StepFailed, "exit_reason", "start_failed", "reason", "the server exited: exit code 1, start_failed")
	noPath(t, h)
}

func noPath(t *testing.T, h *harness) {
	t.Helper()
	for _, r := range h.logs.find(LoadStepMsg) {
		if s := fmt.Sprint(r.Attrs); strings.Contains(s, "planted") || strings.Contains(s, "/logs/") {
			t.Errorf("a step holds a path: %s", s)
		}
	}
}
