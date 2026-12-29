package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// Forward review S3: the probeHelpers history record (readable through the
// HTTP API) says which step failed, the exit code and the nodes, from a
// fixed vocabulary. It never carries the tool's stderr, an agent's message
// or a path of this machine: those go to the scheduler's log only.
func TestHelpers_FailedRecordCarriesNoRawText(t *testing.T) {
	const addr = "192.0.2.7:50123"
	cases := []struct {
		name   string
		setup  func(t *testing.T, s *Scheduler, ph *probeHost, fl *fakeHelperLauncher) (args []string, secrets []string)
		reason string
	}{
		{"tool stderr", func(t *testing.T, s *Scheduler, ph *probeHost, fl *fakeHelperLauncher) ([]string, []string) {
			model, _ := ph.deps.FilePath("w.bin")
			return []string{"failargs", "--rpc", "{addr:w}", "-m", "{file:w.bin}", "/srv/private/thing.so"},
				[]string{addr, model, "/srv/private/thing.so", "the tool says no"}
		}, "tool: exit code 4"},
		{"tool file missing", func(t *testing.T, s *Scheduler, ph *probeHost, fl *fakeHelperLauncher) ([]string, []string) {
			p, err := ph.deps.Engines.ToolPath(enginestore.Ref{Engine: "toy", Build: "p1"}, ph.deps.ToolsPlatform, probeToolName())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			return []string{"echo"}, []string{p}
		}, "preflight"},
		{"launch message", func(t *testing.T, s *Scheduler, ph *probeHost, fl *fakeHelperLauncher) ([]string, []string) {
			fl.res = WorkerResult{Node: "a", Reason: "agent_unreachable", Message: "dial tcp " + addr + ": refused, see /var/lib/agent/x.log"}
			return []string{"echo"}, []string{addr, "/var/lib/agent/x.log", "refused"}
		}, "launch: agent_unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ph := asyncScheduler(t)
			fl := &fakeHelperLauncher{res: WorkerResult{Addrs: map[core.NodeID]string{"a": addr}}}
			s.opts.Workers = fl
			req := helperReq("a")
			args, secrets := tc.setup(t, s, ph, fl)
			req.Args = args
			s.async.begin("k")
			ev := s.runHelperJob(context.Background(), effHelperRun{job: 7, key: "k", scope: "sc", req: req, spec: helperJobSpec()})
			if ev.err == nil {
				t.Fatal("the job did not fail")
			}
			h, _ := scriptHarness(t)
			h.step(helperWantedOn("k", "s1", "a"))
			if len(h.helperRuns) != 1 {
				t.Fatalf("not admitted: %v", h.helperHeld)
			}
			ev.job = h.helperRuns[0].job
			h.step(ev)
			recs := h.histTypes(history.TProbeHelpers)
			if len(recs) != 2 || recs[1].Data["state"] != "failed" {
				t.Fatalf("history %+v", recs)
			}
			b, _ := json.Marshal(recs[1])
			for _, sec := range secrets {
				if sec != "" && strings.Contains(string(b), sec) {
					t.Errorf("the record carries %q: %s", sec, b)
				}
			}
			if r, _ := recs[1].Data["reason"].(string); !strings.HasPrefix(r, tc.reason) {
				t.Errorf("reason %q, want it to start with %q", r, tc.reason)
			}
			// the node's cooldown reason (answered in plans) is the short one too
			if ns := h.c.nodes["a"]; ns != nil {
				for _, sec := range secrets {
					if sec != "" && strings.Contains(ns.helperCoolWhy, sec) {
						t.Errorf("the cooldown reason carries %q: %q", sec, ns.helperCoolWhy)
					}
				}
			}
		})
	}
}

// An agent's reason reaches the record only as a short snake_case code.
func TestLaunchCode(t *testing.T) {
	for in, want := range map[string]string{
		"agent_unreachable": "agent_unreachable", "worker_exited": "worker_exited",
		"": "other", "dial tcp 192.0.2.7:50123": "other", "/var/lib/agent/x.log": "other", "No": "other",
		strings.Repeat("a", 33): "other",
	} {
		if got := launchCode(in); got != want {
			t.Errorf("launchCode(%q) = %q, want %q", in, got, want)
		}
	}
}
