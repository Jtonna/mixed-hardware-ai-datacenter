package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// The nodes of a kind: script load through the API: a node lost under it is
// kept as hung, and a role ended by its agent's memory watchdog is the
// reason of the failed load.

// rolesView is three agent nodes, node-1 to node-3, that take generic
// launches and that a test can take offline.
type rolesView struct {
	fakeView
	mu      sync.Mutex
	offline map[core.NodeID]bool
}

func (v *rolesView) Nodes() []core.Node {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []core.Node
	for i := 1; i <= 3; i++ {
		id := core.NodeID(fmt.Sprintf("node-%d", i))
		out = append(out, core.Node{ID: id, Hostname: string(id), Online: !v.offline[id], Addr: fmt.Sprintf("192.0.2.%d:50052", i),
			TotalMiB: 16000, FreeMiB: 15000, Priority: 1, HeadroomMiB: 1000, LinkMBs: 10, SharedMemory: true})
	}
	return out
}

func (v *rolesView) FetchNode(_ context.Context, id core.NodeID) (core.Node, error) {
	for _, n := range v.Nodes() {
		if n.ID == id {
			return n, nil
		}
	}
	return core.Node{}, context.Canceled
}

func (v *rolesView) EngineFacts(id core.NodeID) (scheduler.EngineNodeFacts, bool) {
	return scheduler.EngineNodeFacts{Name: string(id), Platform: "linux-x86_64-cuda", Capabilities: []string{agentproto.CapGenericLaunch}, MemAvailableMiB: 15000}, true
}

func (v *rolesView) setOnline(id core.NodeID, on bool) {
	v.mu.Lock()
	v.offline[id] = !on
	v.mu.Unlock()
	select {
	case v.ch <- struct{}{}:
	default:
	}
}

// rolesLauncher starts every helper role at once and hands out the serving
// roles' children and the report function, so a test can end either.
type rolesLauncher struct {
	port   int
	kids   fakeLauncher
	served chan *fakeChild // every serving role started
	mu     sync.Mutex
	report func(scheduler.WorkerReport)
	exits  []scheduler.WorkerReport
}

func (l *rolesLauncher) Launch(_ context.Context, spec scheduler.WorkerLaunchSpec, report func(scheduler.WorkerReport)) scheduler.WorkerResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.report = report
	r := scheduler.WorkerResult{LaunchIDs: map[core.NodeID]string{}, Addrs: map[core.NodeID]string{}}
	for i, w := range spec.Workers {
		r.LaunchIDs[w.Node], r.Addrs[w.Node] = "l-"+string(w.Node), fmt.Sprintf("192.0.2.%d:50100", i+1)
	}
	return r
}
func (l *rolesLauncher) Stop(uint64, []core.NodeID) {}
func (l *rolesLauncher) ForceNode(core.NodeID)      {}
func (l *rolesLauncher) LoadDone(uint64)            {}
func (l *rolesLauncher) StartGeneric(context.Context, scheduler.GenericLaunchSpec) (instance.Child, error) {
	c := &fakeChild{port: l.port, exited: make(chan instance.ExitStatus, 1), hold: l.kids.holdCh(), l: &l.kids}
	l.served <- c
	return rolesChild{c}, nil
}

// rolesChild leaves its exit status to the scheduler: fakeChild's
// WaitHealthy would take it.
type rolesChild struct{ *fakeChild }

func (c rolesChild) WaitHealthy(ctx context.Context) error {
	if c.hold == nil {
		return nil
	}
	select {
	case <-c.hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Exits implements scheduler.WorkerExitReader.
func (l *rolesLauncher) Exits(context.Context, uint64) []scheduler.WorkerReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]scheduler.WorkerReport(nil), l.exits...)
}

// Two profiles: "one" runs on node-1 alone; "pair" serves on node-3 with
// helper roles on node-1 and node-2.
const rolesProfiles = `
  one:
    kind: script
    script: |
      def plan(req, fleet):
          return plan([role("node-1", engine("toy"), program = "server", args = ["--port", PORT], needs = mem(device_mib = 1000))], api = "chat")
  pair:
    kind: script
    script: |
      def plan(req, fleet):
          e = engine("toy")
          def helper(n, name):
              return role(n, e, program = "server", args = ["--port", PORT], needs = mem(device_mib = 1000), name = name)
          host = role("node-3", e, program = "server", args = ["--port", PORT, "--peers", addr("w1"), addr("w2")],
                      needs = mem(device_mib = 1000), name = "host", serves = True)
          return plan([helper("node-1", "w1"), helper("node-2", "w2"), host], api = "chat")
`

func rolesEnv(t *testing.T) (*env, *rolesView, *rolesLauncher) {
	t.Helper()
	return rolesEnvWith(t, "", nil)
}

// rolesEnvWith is rolesEnv with more settings under defaults (", key: value")
// and a prober for the worker health connect probe.
func rolesEnvWith(t *testing.T, defaults string, probe scheduler.WorkerProber) (*env, *rolesView, *rolesLauncher) {
	t.Helper()
	cfg, err := config.ParseWithOptions([]byte(`
listen: ":0"
fleet: {url: "http://127.0.0.1:1", local_node: host-1}
models_dir: /models
defaults: {ttl: 0s, membership: agents`+defaults+`}
tiers:
  - {match: {hostname: "node-*"}, priority: 1, headroom_mib: 1000, link_mb_s: 10}
profiles:`+rolesProfiles), config.Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := enginestore.Open(t.TempDir())
	if _, err := d.Import(enginePkg(t, "toy", "b1")); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(chatOK))
	t.Cleanup(up.Close)
	view := &rolesView{fakeView: fakeView{ch: make(chan struct{}, 1)}, offline: map[core.NodeID]bool{}}
	l := &rolesLauncher{port: up.Listener.Addr().(*net.TCPAddr).Port, served: make(chan *fakeChild, 8)}
	hist := openStore(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	sched, err := scheduler.New(cfg, scheduler.Options{View: view, Launcher: &fakeLauncher{port: l.port}, Workers: l, WorkerProber: probe, History: hist, Logger: quiet, Scripts: scheduler.ScriptDeps{Engines: d}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sched.Run(ctx); close(done) }()
	e := &env{t: t, cfg: cfg, sched: sched, logs: &syncBuf{}, clock: time.Now()}
	e.api = New(cfg, sched, Options{History: hist, Engines: d, Logger: quiet, PingInterval: 40 * time.Millisecond})
	e.front = httptest.NewServer(e.api)
	t.Cleanup(func() {
		e.front.CloseClientConnections()
		e.front.Close()
		cancel()
		<-done
		e.api.Close()
	})
	return e, view, l
}

// loadReady loads profile and waits until it is ready.
func loadReady(t *testing.T, e *env, profile string) {
	t.Helper()
	if err := e.sched.Load(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
	eventually(t, profile+" ready", func() bool {
		rs, _ := jsonOf(t, body(t, e.get("/running")))["running"].([]any)
		return len(rs) == 1 && rs[0].(map[string]any)["model"] == profile && rs[0].(map[string]any)["state"] == "ready"
	})
}

func statusNode(t *testing.T, e *env, id string) map[string]any {
	t.Helper()
	st := jsonOf(t, body(t, e.get("/api/status")))
	for _, n := range st["view"].(map[string]any)["nodes"].([]any) {
		if n := n.(map[string]any); n["id"] == id {
			return n
		}
	}
	t.Fatalf("node %s not in status", id)
	return nil
}

func nodeHealth(t *testing.T, e *env, id string) map[string]any {
	t.Helper()
	h, _ := statusNode(t, e, id)["health"].(map[string]any)
	return h
}

// A node lost under a script's instance is reported as hung, in the event
// and in the status, until it is back. The other nodes of the instance are
// not blamed.
func TestWorkerHealth_NodeLostUnderAScript(t *testing.T) {
	e, view, _ := rolesEnv(t)
	c := openEvents(t, e)
	loadReady(t, e, "pair")
	view.setOnline("node-1", false)

	// next is the health of the next workerHealth event, which is node-1's.
	next := func() map[string]any {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); { // a stream with no such event still has its pings
			raw, ping := c.next(5 * time.Second)
			if ping {
				continue
			}
			msg := jsonOf(t, raw)
			if msg["type"] != "workerHealth" {
				continue
			}
			ev := jsonOf(t, msg["data"].(string))
			if ev["node"] != "node-1" {
				t.Fatalf("event for %v", ev)
			}
			h, _ := ev["health"].(map[string]any)
			return h
		}
		t.Fatal("no workerHealth event")
		return nil
	}
	if h := next(); h["state"] != "hung" {
		t.Fatalf("event health %v", h)
	}
	h := nodeHealth(t, e, "node-1")
	if h == nil {
		t.Fatal("no health in the status")
	}
	ch, sf := h["channels"].(map[string]any), h["silent_for_s"].(map[string]any)
	if h["state"] != "hung" || ch["heartbeat"] != "silent" || ch["probe"] != "unknown" || ch["upload"] != "unknown" {
		t.Fatalf("health %v", h)
	}
	if _, ok := h["since"].(float64); !ok {
		t.Fatalf("since = %v, want unix ms", h["since"])
	}
	if _, ok := sf["heartbeat"].(float64); !ok || len(sf) != 1 {
		t.Fatalf("silent_for_s %v", sf)
	}
	if n := statusNode(t, e, "node-1"); n["quarantine_reason"] != "node_lost" {
		t.Fatalf("the lost node is not quarantined: %v", n)
	}
	for _, id := range []string{"node-2", "node-3"} {
		if h := nodeHealth(t, e, id); h != nil && h["state"] != "ok" {
			t.Fatalf("%s health %v", id, h)
		}
	}

	view.setOnline("node-1", true)
	if h := next(); h["state"] != "ok" {
		t.Fatalf("event health after the return %v", h)
	}
	eventually(t, "node-1 no longer hung", func() bool { h := nodeHealth(t, e, "node-1"); return h == nil || h["state"] == "ok" })
}

// Health is for the nodes of an instance: a node that only an unloaded
// profile's plan names has none, also when another node has one.
func TestWorkerHealthOmittedForANodeNoInstanceUses(t *testing.T) {
	e, view, _ := rolesEnv(t)
	none := func(when string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if n := statusNode(t, e, id); n["health"] != nil {
				t.Fatalf("%s: %s has health %v with no instance", when, id, n["health"])
			}
		}
	}
	none("before any plan", "node-1", "node-2", "node-3")
	resp := e.post("/api/plan", `{"model":"pair"}`)
	if b := body(t, resp); resp.StatusCode != 200 || !strings.Contains(b, "node-2") {
		t.Fatalf("plan: %d %s", resp.StatusCode, b)
	}
	none("planned, not loaded", "node-1", "node-2", "node-3")
	loadReady(t, e, "one")
	view.setOnline("node-1", false)
	view.setOnline("node-2", false)
	eventually(t, "node-1 reported as hung", func() bool { return nodeHealth(t, e, "node-1")["state"] == "hung" })
	eventually(t, "node-2 seen offline", func() bool { return statusNode(t, e, "node-2")["online"] == false })
	none("node-1 lost under one", "node-2", "node-3")
}

// A role ended by its agent's memory watchdog while the load starts is the
// failure reason, in the answer and in the history, also when the serving
// role ends first and another role ended with it.
func TestScriptRoleKilledForMemoryIsTheFailureReason(t *testing.T) {
	const why = "MemAvailable 900 MiB fell below the watchdog floor of 1000 MiB"
	kill := scheduler.WorkerReport{Node: "node-1", Role: "w1", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitWatchdog, Message: why}}
	crash := scheduler.WorkerReport{Node: "node-2", Role: "w2", Exit: &agentproto.ExitInfo{Reason: agentproto.ExitCrashed}}
	for _, c := range []struct {
		name string
		end  func(l *rolesLauncher, host *fakeChild)
		also string
	}{
		{"the role reports first", func(l *rolesLauncher, _ *fakeChild) {
			l.mu.Lock()
			report := l.report
			l.mu.Unlock()
			report(kill)
		}, ""},
		{"the serving role ends first", func(l *rolesLauncher, host *fakeChild) {
			l.mu.Lock()
			l.exits = []scheduler.WorkerReport{crash, kill}
			l.mu.Unlock()
			host.once.Do(func() { host.exited <- instance.ExitStatus{Code: 134}; close(host.exited) })
		}, "the host program then ended"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _, l := rolesEnv(t)
			l.kids.setHold(make(chan struct{})) // the serving role never gets ready
			type answer struct {
				status int
				body   string
			}
			got := make(chan answer, 1)
			go func() {
				resp, err := http.Post(e.front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"pair","messages":[]}`))
				if err != nil {
					got <- answer{0, err.Error()}
					return
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				got <- answer{resp.StatusCode, string(b)}
			}()
			select {
			case host := <-l.served:
				c.end(l, host)
			case a := <-got:
				t.Fatalf("answered before the serving role started: %d %s", a.status, a.body)
			case <-time.After(5 * time.Second):
				t.Fatal("the serving role was not started")
			}
			select {
			case a := <-got:
				if a.status != http.StatusBadGateway || !strings.Contains(a.body, "role w1 on node-1 exited: watchdog ("+why+")") ||
					!strings.Contains(a.body, c.also) || strings.Contains(a.body, "w2") {
					t.Fatalf("answer %d %s", a.status, a.body)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no answer")
			}
			evs := getJSONBody(t, e, "/api/history?type="+history.TWorkerExited+"&profile=pair")["events"].([]any)
			if len(evs) != 1 {
				t.Fatalf("workerExited events %v", evs)
			}
			ev := evs[0].(map[string]any)
			if x, _ := ev["data"].(map[string]any)["exit"].(map[string]any); x["reason"] != string(agentproto.ExitWatchdog) || x["message"] != why ||
				fmt.Sprint(ev["nodes"]) != "[node-1]" {
				t.Fatalf("event %v", ev)
			}
		})
	}
}
