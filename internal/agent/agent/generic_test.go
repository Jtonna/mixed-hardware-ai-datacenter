package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// pingEngine is a container engine that only answers Ping and Info.
type pingEngine struct {
	runner.ContainerEngine
	err    error
	nvidia bool
}

func (p *pingEngine) Ping(context.Context) error { return p.err }
func (p *pingEngine) HasNvidiaRuntime(context.Context) (bool, error) {
	return p.nvidia, nil
}

// Every agent of this release advertises generic_launch; container_launch
// only with the switch on and a container engine that answers.
func hasCap(a *Agent, c string) bool { r := a.RegisterRequest(); return r.HasCapability(c) }

func TestGenericCapabilities(t *testing.T) {
	e := newTenv(t)
	req := e.a.RegisterRequest()
	if !req.HasCapability(agentproto.CapGenericLaunch) || req.HasCapability(agentproto.CapContainerLaunch) {
		t.Fatalf("%v", req.Capabilities)
	}
	eng := &pingEngine{err: errors.New("dial unix /var/run/docker.sock: connect: no such file or directory")}
	// The switch off: an engine that answers is still not used.
	e = newTenvWith(t, func(o *Options, d *Deps) { d.ContainerEngine = &pingEngine{} })
	if hasCap(e.a, agentproto.CapContainerLaunch) || e.a.Container != nil {
		t.Fatal("container_launch without the switch")
	}
	e = newTenvWith(t, func(o *Options, d *Deps) { o.ContainerLaunch, d.ContainerEngine = true, eng })
	if hasCap(e.a, agentproto.CapContainerLaunch) {
		t.Fatal("container_launch while the socket does not answer")
	}
	eng.err, eng.nvidia = nil, true
	if !hasCap(e.a, agentproto.CapContainerLaunch) {
		t.Fatal("container_launch once the socket answers")
	}
	if !e.a.Container.Nvidia {
		t.Fatal("the Nvidia runtime is recorded")
	}
	eng.err = errors.New("gone")
	if hasCap(e.a, agentproto.CapContainerLaunch) {
		t.Fatal("container_launch after the socket stopped answering")
	}
	// A container launch is refused while the engine does not answer.
	r := agentproto.LaunchRequest{LaunchID: "ln-c", Role: agentproto.RoleEngine, Release: "0.1.0", LeaseTTLS: 20,
		Generic: &agentproto.GenericSpec{Engine: "e", Build: "b", Runtime: agentproto.RuntimeContainer,
			Image: "registry.example/x@sha256:" + strings.Repeat("ab", 32)}}
	e.a.RecoverLaunch(context.Background())
	e.a.mu.Lock()
	e.a.paused = false
	e.a.mu.Unlock()
	w := e.do("POST", agentproto.PathLaunch, r, fromPotluck)
	if w.Code != 501 || !strings.Contains(w.Body.String(), agentproto.ReasonRuntimeUnsupported) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// A generic launch end to end on a Docker install (child runner): the
// engine set is fetched from Potluck's store routes on demand, verified,
// run, reported in the heartbeat, and stopped through the same routes as
// a worker.
func TestGenericLaunchEndToEnd(t *testing.T) {
	port := freePort(t)
	e := newTenvWith(t, func(o *Options, d *Deps) { o.EnginePortMin, o.EnginePortMax = port, port })
	prog, _ := os.ReadFile(agenttest.Install(t, t.TempDir(), "rpc-server")) // a program that listens on --host/--port
	sum := sha256.Sum256(prog)
	man := agentproto.EngineManifest{Schema: 1, Engine: "eng", Build: "b1", Runtime: agentproto.RuntimeProgram,
		Platforms: map[string]agentproto.EngineFileSet{"linux-amd64-vulkan": {Files: []agentproto.EngineFile{
			{Path: "bin/serve", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(prog)), Mode: "0755"}}}}}
	mb, _ := json.Marshal(man)
	e.pl.set(func() {
		e.pl.files["/api/pool/engines/eng/b1/manifest"] = mb
		e.pl.files["/api/pool/engines/eng/b1/files/linux-amd64-vulkan/bin/serve"] = prog
	})
	e.start()
	e.waitReady()
	req := agentproto.LaunchRequest{LaunchID: "ln-e1", Role: agentproto.RoleEngine, Release: "0.1.0", Label: "engine test",
		LeaseTTLS: 20, MinMemAvailableMiB: 1000, Generic: &agentproto.GenericSpec{Engine: "eng", Build: "b1",
			Runtime: agentproto.RuntimeProgram, Program: "bin/serve", Args: []string{"--host", "{bind}", "--port", "{port}"},
			ExpectRAMMiB: 500}}
	w := e.do("POST", agentproto.PathLaunch, req, fromPotluck)
	if w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var st agentproto.LaunchState
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Role != agentproto.RoleEngine || st.Port != port || st.Build != "b1" {
		t.Fatalf("%+v", st)
	}
	agenttest.Eventually(t, 20*time.Second, "ready", func() bool {
		json.Unmarshal(e.do("GET", agentproto.PathLaunch, nil, fromPotluck).Body.Bytes(), &st)
		return st.State == agentproto.StateReady
	})
	agenttest.Eventually(t, 10*time.Second, "engine_sets in a heartbeat", func() bool {
		hb := e.pl.lastBeat()
		return len(hb.EngineSets) == 1 && hb.EngineSets[0] == agentproto.EngineSet{Engine: "eng", Build: "b1", Bytes: int64(len(prog))} &&
			hb.Role == agentproto.RoleEngine && hb.LaunchID != nil && *hb.LaunchID == "ln-e1"
	})
	if !e.a.Engines.InUse("eng", "b1") {
		t.Fatal("in use while it runs")
	}
	if w := e.do("POST", "/launch/ln-e1/lease", nil, fromPotluck); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := e.do("DELETE", "/launch/ln-e1", nil, fromPotluck); w.Code != 200 {
		t.Fatal(w.Code)
	}
	agenttest.Eventually(t, 20*time.Second, "exited", func() bool {
		json.Unmarshal(e.do("GET", agentproto.PathLaunch, nil, fromPotluck).Body.Bytes(), &st)
		return st.State == agentproto.StateExited
	})
	if st.Exit.Reason != agentproto.ExitStopped {
		t.Fatalf("%+v", st.Exit)
	}
	if e.a.Engines.InUse("eng", "b1") {
		t.Fatal("released at exit")
	}
	// Old release folders go; the engine sets stay.
	e.a.Programs.DeleteOldReleases(false)
	if len(e.a.Engines.Sets()) != 1 {
		t.Fatal("engine sets were deleted with the old releases")
	}
	// A set Potluck does not have: engine_not_held, nothing started.
	req.LaunchID, req.Generic.Build = "ln-e2", "b2"
	w = e.do("POST", agentproto.PathLaunch, req, fromPotluck)
	if w.Code != 424 || !strings.Contains(w.Body.String(), agentproto.ReasonEngineNotHeld) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// sweepEngine lists containers and records removals.
type sweepEngine struct {
	pingEngine
	list    []runner.ContainerState
	removed []string
}

func (s *sweepEngine) List(context.Context, string) ([]runner.ContainerState, error) { return s.list, nil }
func (s *sweepEngine) Kill(context.Context, string, string) error                    { return nil }
func (s *sweepEngine) Remove(_ context.Context, id string) error {
	s.removed = append(s.removed, id)
	return nil
}

// At the first registration with the engine answering, the agent removes
// its own node's engine containers that no launch names, once; another
// node's containers and foreign ones stay.
func TestOrphanContainersSweptAtStart(t *testing.T) {
	eng := &sweepEngine{}
	e := newTenvWith(t, func(o *Options, d *Deps) { o.ContainerLaunch, d.ContainerEngine = true, eng })
	if err := e.a.ResolveIdentity(); err != nil {
		t.Fatal(err)
	}
	node := e.a.ident.ID
	mk := func(id, unit, n string) runner.ContainerState {
		l := map[string]string{runner.LabelUnit: unit}
		if n != "" {
			l[runner.LabelNode] = n
		}
		return runner.ContainerState{ID: id, Name: runner.ContainerName(unit), Running: true, Labels: l}
	}
	eng.list = []runner.ContainerState{mk("c1", "potluck-launch-old1", node), mk("c2", "potluck-launch-other", "another-node"),
		mk("c3", "potluck-launch-nolabel", ""), {ID: "c4", Name: "potluck-x", Running: true}}
	// Before the re-adoption nothing is swept.
	e.a.RegisterRequest()
	if len(eng.removed) != 0 {
		t.Fatal("swept before the re-adoption")
	}
	if err := e.a.RecoverLaunch(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.a.RegisterRequest()
	if strings.Join(eng.removed, ",") != "c1" {
		t.Fatalf("removed %v", eng.removed)
	}
	eng.list = append(eng.list, mk("c5", "potluck-launch-new", node))
	e.a.RegisterRequest()
	if strings.Join(eng.removed, ",") != "c1" {
		t.Fatalf("swept twice: %v", eng.removed)
	}
}
