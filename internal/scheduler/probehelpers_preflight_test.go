package scheduler

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Review M2: a probe that cannot run is refused before any helper starts.
// Everything that can be known on this machine before a launch (the memory
// cap, a refused sandbox or a kept failed sandbox check, the tool's file,
// a Windows script, a {file:} the catalog lacks) is checked by preflight, in
// the script's run (the script gets the error at once, the core is never
// asked) and again in the job before its launch.

func TestHelpers_PreflightRefusesBeforeAnyLaunch(t *testing.T) {
	cases := []struct {
		name, want string
		setup      func(t *testing.T, ph *probeHost, req *script.ProbeRequest)
	}{
		{"memory above the cap", "above this scheduler's probe memory cap", func(_ *testing.T, _ *probeHost, req *script.ProbeRequest) {
			req.MemoryMiB = 999999
		}},
		{"sandbox refused", "probe refused", func(_ *testing.T, ph *probeHost, _ *script.ProbeRequest) {
			ph.euid = func() int { return 1000 }
			ph.goos = "linux"
			ph.deps.Sandbox.UnsandboxedDev = false
		}},
		{"kept failed sandbox check", "sandbox check failed earlier", func(_ *testing.T, ph *probeHost, _ *script.ProbeRequest) {
			ph.euid = func() int { return 0 }
			ph.goos = "linux"
			ph.check = &sandboxCheck{at: time.Now(), err: errors.New("uid 64999 can write /x")}
		}},
		{"tool file missing", "tool", func(t *testing.T, ph *probeHost, req *script.ProbeRequest) {
			p, err := ph.deps.Engines.ToolPath(enginestore.Ref{Engine: "toy", Build: "p1"}, ph.deps.ToolsPlatform, req.Tool)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}},
		{"bad file token", "not in the catalog", func(_ *testing.T, _ *probeHost, req *script.ProbeRequest) {
			req.Args = append(req.Args, "{file:nope.bin}")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ph := asyncScheduler(t)
			fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": "192.0.2.1:50100"}}}
			s.opts.Workers = fl
			req := helperReq("a")
			tc.setup(t, ph, &req)
			h := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
			_, pending, err := h.ProbeAsync(withProbeScope(context.Background(), "src"), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("script's run: pending=%q err=%v, want an error with %q", pending, err, tc.want)
			}
			if _, asked := takeWanted(t, s); asked {
				t.Fatal("the core was asked for helpers")
			}
			// the job checks again before its launch
			g := agentproto.GenericSpec{Engine: "toy", Build: "p1", Runtime: "program", Program: "serve"}
			spec := WorkerLaunchSpec{IID: 7, Workers: []WorkerTarget{{Node: "a", Generic: &g, Role: "w"}}}
			s.async.begin("k")
			ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: req, spec: spec})
			if ev.err == nil || !strings.Contains(ev.err.Error(), tc.want) {
				t.Fatalf("job: %v", ev.err)
			}
			if len(fl.specs) != 0 {
				t.Fatalf("%d helper launches", len(fl.specs))
			}
			if len(ev.failedNodes) != 0 {
				t.Fatalf("a node was blamed: %v", ev.failedNodes)
			}
		})
	}
}

// A Windows script tool is refused before any launch too.
func TestHelpers_PreflightRefusesAWindowsScript(t *testing.T) {
	_, ph := probeStore(t, map[string][]byte{"fit.cmd": []byte("@echo off\r\n")}, nil)
	s, _ := asyncScheduler(t)
	s.probes = ph
	fl := &fakeHelperLauncher{}
	s.opts.Workers = fl
	req := helperReq("a")
	req.Tool = "fit.cmd"
	h := runHost{s: s, nodes: factsA(), mayStart: true, profile: "p"}
	if _, _, err := h.ProbeAsync(withProbeScope(context.Background(), "src"), req); err == nil || !strings.Contains(err.Error(), "Windows script") {
		t.Fatalf("%v", err)
	}
	if _, asked := takeWanted(t, s); asked || len(fl.specs) != 0 {
		t.Fatal("helpers were asked for or launched")
	}
}
