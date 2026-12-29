package script

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// asyncHost is the fake host with ProbeAsync: pending until answer is set.
type asyncHost struct {
	*fakeHost
	mu     sync.Mutex
	reqs   []ProbeRequest
	answer string
	err    error
}

func (h *asyncHost) ProbeAsync(_ context.Context, req ProbeRequest) ([]byte, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reqs = append(h.reqs, req)
	switch {
	case h.err != nil:
		return nil, "", h.err
	case h.answer == "":
		return nil, "its helpers run now", nil
	}
	return []byte(h.answer), "", nil
}

const helperScript = `
def plan(req, fleet):
    e = engine("llama")
    w = role("n2", e, program = "rpc-server", args = ["--host", BIND, "--port", PORT], name = "w")
    p = probe(e, "fit", ["--rpc", addr("w"), "-m", files.path("models/qwen.gguf")], helpers = [w], wait = False, memory_mib = 3000)
    if p == None:
        fail("not yet")
    h = role("n1", e, program = "server", args = ["--port", PORT], needs = mem(device_mib = p["mib"]), serves = True)
    return plan([h], api = "chat")
`

// A pending probe answers None, and the run is pending whatever the script
// does with it (here it fails): Plan.Pending says why, nothing else.
func TestProbeAsync_PendingAnswersNoneAndTheRunIsPending(t *testing.T) {
	h := &asyncHost{fakeHost: newHost()}
	p, err := runScript(t, h, helperScript)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Pending) != 1 || !strings.Contains(p.Pending[0], "probe llama fit: its helpers run now") || len(p.Roles) != 0 {
		t.Fatalf("%+v", p)
	}
	if len(h.reqs) != 1 {
		t.Fatalf("%d requests", len(h.reqs))
	}
	r := h.reqs[0]
	if r.Wait || r.MemoryMiB != 3000 || len(r.Helpers) != 1 || r.Helpers[0].Node != "n2" || r.Helpers[0].Program != "rpc-server" ||
		strings.Join(r.Args, " ") != "--rpc {addr:w} -m {file:models/qwen.gguf}" {
		t.Fatalf("request %+v", r)
	}
	// answered: the plan is the script's own, with no pending
	h.answer = `{"mib": 7000}`
	p, err = runScript(t, h, helperScript)
	if err != nil || len(p.Pending) != 0 || len(p.Roles) != 1 || p.Roles[0].Needs.DeviceMiB != 7000 {
		t.Fatalf("%+v %v", p, err)
	}
}

// A script that gets a plan out of a run with a pending probe still has
// Pending set: such a plan is never launched.
func TestProbeAsync_PlanWithPendingKeepsPending(t *testing.T) {
	h := &asyncHost{fakeHost: newHost()}
	p, err := runScript(t, h, `
def plan(req, fleet):
    e = engine("llama")
    probe(e, "fit", [], wait = False)
    return plan([role("n1", e, program = "server", serves = True)], api = "chat")
`)
	if err != nil || len(p.Pending) != 1 || len(p.Roles) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
}

// The shape of a probe with helpers is checked before the host sees it.
func TestProbeAsync_Refused(t *testing.T) {
	for name, src := range map[string]string{
		"helpers wait": `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w")])`,
		"needs":        `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", needs = mem(device_mib = 1))], wait = False)`,
		"serves":       `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", serves = True)], wait = False)`,
		"file":         `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", args = [files.path("models/qwen.gguf")])], wait = False)`,
		"key":          `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", env = {"K": KEY})], wait = False)`,
		"addr helper":  `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", args = [addr("w")])], wait = False)`,
		"same node":    `probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w"), role("n2", e, program = "rpc-server", name = "v")], wait = False)`,
		"same name":    `probe(e, "fit", [], helpers = [role("n1", e, program = "rpc-server", name = "w"), role("n2", e, program = "rpc-server", name = "w")], wait = False)`,
		"not a role":   `probe(e, "fit", [], helpers = ["n2"], wait = False)`,
		"addr unknown": `probe(e, "fit", [addr("x")], helpers = [role("n2", e, program = "rpc-server", name = "w")], wait = False)`,
		"memory":       `probe(e, "fit", [], memory_mib = 0)`,
		"wait type":    `probe(e, "fit", [], wait = 1)`,
	} {
		h := &asyncHost{fakeHost: newHost()}
		_, err := runScript(t, h, "def plan(req, fleet):\n    e = engine(\"llama\")\n    "+src+"\n    fail(\"ran\")\n")
		if err == nil || strings.Contains(err.Error(), "ran") || len(h.reqs) != 0 {
			t.Errorf("%s: %v (host asked %d times)", name, err, len(h.reqs))
		}
	}
}

// A host without ProbeAsync refuses the new arguments; a plain probe keeps
// the plain path.
func TestProbeAsync_PlainHostRefusesPlainProbeUnchanged(t *testing.T) {
	h := newHost()
	_, err := runScript(t, h, "def plan(req, fleet):\n    e = engine(\"llama\")\n    probe(e, \"meta\", [], wait = False)\n    fail(\"ran\")\n")
	if err == nil || !strings.Contains(err.Error(), "cannot run probes with helpers, wait or memory_mib") {
		t.Fatalf("%v", err)
	}
	ah := &asyncHost{fakeHost: newHost()}
	p, err := runScript(t, ah, `
def plan(req, fleet):
    e = engine("llama")
    m = probe(e, "meta", [])
    return plan([role("n1", e, program = "server", serves = True, needs = mem(device_mib = m["layers"]))], api = "chat")
`)
	if err != nil || len(ah.reqs) != 0 || ah.probes != 1 || p.Roles[0].Needs.DeviceMiB != 64 || p.Pending != nil {
		t.Fatalf("%+v %v reqs %d probes %d", p, err, len(ah.reqs), ah.probes)
	}
}

// Review M4: a helper loads no model. MODELS (the models folder) in its
// args or env and a role(files=) of its own are refused like {file:}.
func TestProbeAsync_HelperRefusesModelsAndFiles(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"models arg":   {`probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", args = ["-m", MODELS + "/big.gguf"])], wait = False)`, "names the models folder"},
		"models env":   {`probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", env = {"M": MODELS})], wait = False)`, "names the models folder"},
		"files":        {`probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", files = [files.path("models/qwen.gguf")])], wait = False)`, "gets no model files"},
		"files, empty": {`probe(e, "fit", [], helpers = [role("n2", e, program = "rpc-server", name = "w", files = [])], wait = False)`, "gets no model files"},
	} {
		h := &asyncHost{fakeHost: newHost()}
		_, err := runScript(t, h, "def plan(req, fleet):\n    e = engine(\"llama\")\n    "+tc.src+"\n    fail(\"ran\")\n")
		if err == nil || !strings.Contains(err.Error(), tc.want) || len(h.reqs) != 0 {
			t.Errorf("%s: %v (host asked %d times), want %q", name, err, len(h.reqs), tc.want)
		}
	}
}

// Mutation 4 of the R6a review: at most MaxProbeHelpers helpers.
func TestProbeAsync_HelperBound(t *testing.T) {
	src := func(n int) string {
		var b strings.Builder
		b.WriteString("def plan(req, fleet):\n    e = engine(\"llama\")\n    hs = []\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "    hs.append(role(\"h%d\", e, program = \"rpc-server\", name = \"w%d\"))\n", i, i)
		}
		b.WriteString("    probe(e, \"fit\", [], helpers = hs, wait = False)\n    fail(\"ran\")\n")
		return b.String()
	}
	host := func() *asyncHost {
		h := &asyncHost{fakeHost: newHost()}
		for i := 0; i <= MaxProbeHelpers; i++ {
			f := h.nodes[1]
			f.ID, f.Name = fmt.Sprintf("h%d", i), fmt.Sprintf("h%d", i)
			h.nodes = append(h.nodes, f)
		}
		return h
	}
	h := host()
	if _, err := runScript(t, h, src(MaxProbeHelpers)); len(h.reqs) != 1 {
		t.Fatalf("%d helpers: %v (asked %d)", MaxProbeHelpers, err, len(h.reqs))
	}
	h = host()
	if _, err := runScript(t, h, src(MaxProbeHelpers+1)); err == nil || !strings.Contains(err.Error(), "at most 16") || len(h.reqs) != 0 {
		t.Fatalf("%d helpers: %v (asked %d)", MaxProbeHelpers+1, err, len(h.reqs))
	}
}
