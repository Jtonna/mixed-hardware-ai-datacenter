package scheduler

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Per-role files and ready timeouts through the scheduler: the helper's
// launch carries its own files and its own wait limit, the serving role's
// load deadline is its own timeout, and the plan check shows both per role.

func roleKwScript(workerKw, hostKw string) string {
	return `
def plan(req, fleet):
    e = engine("fake")
    m = files.path("m/w.bin")
    w = role("d", e, program = "serve", name = "worker", args = ["--port", PORT, "--host", BIND],
             needs = mem(device_mib = 2000)` + workerKw + `)
    h = role("a", e, program = "serve", name = "host", serves = True,
             args = ["--port", PORT, "-m", m, "--peer", addr("worker")], needs = mem(device_mib = 3000)` + hostKw + `)
    return plan([w, h], api = "chat", ready_timeout_s = 90)
`
}

func TestScript_RoleFilesAndTimeouts(t *testing.T) {
	for _, c := range []struct {
		name             string
		workerKw, hostKw string
		workerFiles      []string
		workerLimit      time.Duration // WorkerTarget.StartTimeout (0: the load's)
		hostLoad         time.Duration
	}{
		{"defaults: the plan's", "", "", []string{"m/w.bin"}, 0, 90 * time.Second},
		{"own files and timeouts", ", files = [], ready_timeout_s = 600", ", ready_timeout_s = 200", []string{}, 600 * time.Second, 200 * time.Second},
		{"a shorter own timeout", ", ready_timeout_s = 10", "", []string{"m/w.bin"}, 10 * time.Second, 90 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _ := scriptHarness(t)
			p := h.scripted("s", roleKwScript(c.workerKw, c.hostKw))
			h.viewChanged()

			// the plan check shows each role's files and timeout
			r := h.c.scriptDryPlan(p, mustPlan(t, h, "s"), nil, 0)
			wantLimit := 90
			if c.workerLimit > 0 {
				wantLimit = int(c.workerLimit / time.Second)
			}
			if r.Script == nil || len(r.Script.Roles) != 2 {
				t.Fatalf("plan check %+v", r.Script)
			}
			wv, hv := r.Script.Roles[0], r.Script.Roles[1]
			if !slices.Equal(wv.Files, c.workerFiles) || wv.Files == nil || wv.ReadyTimeoutS != wantLimit ||
				!slices.Equal(hv.Files, []string{"m/w.bin"}) || hv.ReadyTimeoutS != int(c.hostLoad/time.Second) {
				t.Fatalf("plan check roles %+v %+v", wv, hv)
			}

			h.request("s")
			l := h.lastLaunch()
			if l.spec.StartTimeout != 90*time.Second || len(l.spec.Workers) != 1 {
				t.Fatalf("spec %+v", l.spec)
			}
			wt := l.spec.Workers[0]
			if wt.StartTimeout != c.workerLimit || !slices.Equal(wt.Generic.Files, c.workerFiles) || wt.Generic.Files == nil {
				t.Fatalf("helper target limit %v files %#v", wt.StartTimeout, wt.Generic.Files)
			}
			h.rolesUp(map[core.NodeID]string{"d": "192.0.2.3:50101"})
			g := h.lastGeneric()
			if !slices.Equal(g.Spec.Files, []string{"m/w.bin"}) {
				t.Fatalf("serving role files %v", g.Spec.Files)
			}
			in := h.inst("s")
			if in.loadTimeout != c.hostLoad {
				t.Fatalf("serving role's load timeout %v, want %v", in.loadTimeout, c.hostLoad)
			}
			v := h.c.instScriptView(in)
			if !slices.Equal(v.Roles[0].Files, c.workerFiles) || v.Roles[0].ReadyTimeoutS != wantLimit {
				t.Fatalf("status roles %+v", v.Roles[0])
			}
		})
	}
}

// The serving role's own timeout is the load deadline: past the plan's but
// within its own the load is still starting; past its own it fails.
func TestScript_ServingRoleOwnTimeout(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", `
def plan(req, fleet):
    e = engine("fake")
    r = role("a", e, program = "serve", name = "serve", args = ["--port", PORT], needs = mem(device_mib = 4000), ready_timeout_s = 300)
    return plan([r], api = "chat", ready_timeout_s = 120)
`)
	h.viewChanged()
	h.request("s")
	if in := h.inst("s"); in.loadTimeout != 300*time.Second {
		t.Fatalf("load timeout %v", in.loadTimeout)
	}
	h.advance(200 * time.Second)
	h.viewChanged()
	h.wantState("s", "starting")
	h.advance(110 * time.Second)
	h.viewChanged()
	if in := h.c.insts["s"]; in != nil && in.state == stStarting {
		t.Fatalf("still starting past the role's own timeout")
	}
}

// A serving role's own timeout shorter than the plan's is the load deadline
// too: the load fails at the role's limit with the load-timeout message.
func TestScript_ServingRoleShorterOwnTimeout(t *testing.T) {
	h, _ := scriptHarness(t)
	h.scripted("s", `
def plan(req, fleet):
    e = engine("fake")
    r = role("a", e, program = "serve", name = "serve", args = ["--port", PORT], needs = mem(device_mib = 4000), ready_timeout_s = 30)
    return plan([r], api = "chat", ready_timeout_s = 120)
`)
	h.viewChanged()
	w := h.request("s")
	if in := h.inst("s"); in.loadTimeout != 30*time.Second {
		t.Fatalf("load timeout %v", in.loadTimeout)
	}
	h.advance(20 * time.Second)
	h.viewChanged()
	h.wantState("s", "starting")
	h.advance(15 * time.Second)
	h.viewChanged()
	if in := h.c.insts["s"]; in != nil && in.state == stStarting {
		t.Fatalf("still starting past the role's own timeout")
	}
	if a, ok := h.peek(w); !ok || a.err == nil || !strings.Contains(a.err.Message, "load timeout (30s) passed") {
		t.Fatalf("want the load-timeout failure, got %+v %v", a.err, ok)
	}
}
