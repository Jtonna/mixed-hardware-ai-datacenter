package scheduler

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
)

// A llama profile whose model path the path rule refuses is a configuration
// state: every request is answered with the rule's text, as an invalid
// script profile is, and the profile is not backed off.
func TestModelPathRule_EveryRequestGetsTheReason(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000, func(p *core.Profile) { p.Model = ".trash/0123/a.gguf" })
	// ConfigNeeds refuses the path; the fake needs provider does the same
	h.needErr["m"] = errors.New(`model file of profile "m": model path ".trash/0123/a.gguf" has a part that starts with a dot (".trash")`)
	for i := range 3 {
		w := h.request("m")
		h.step(evTick{})
		e := h.failed(w, http.StatusServiceUnavailable, ReasonScriptRefused)
		if !strings.HasPrefix(e.Message, "profile m: ") || !strings.Contains(e.Message, "starts with a dot") {
			t.Fatalf("request %d: message %q, want the path rule's text", i+1, e.Message)
		}
		if b, on := h.c.backoffActive("m"); on {
			t.Fatalf("request %d: the profile is backed off: %+v", i+1, b)
		}
	}
	if n := len(h.of(history.TProfileBackedOff)); n != 0 {
		t.Fatalf("%d backoff events, want none", n)
	}
	if n := len(h.of(history.TLoadFinished)); n != 0 {
		t.Fatalf("%d load events, want none", n)
	}
	if n := len(h.of(history.TRequestRefused)); n == 0 {
		t.Fatal("the refusal is not recorded")
	}
	r := h.c.dryPlan("m")
	if r.Action != PlanReject || !strings.HasPrefix(r.Reason, "profile m: ") || !strings.Contains(r.Reason, "starts with a dot") {
		t.Fatalf("plan %s %q, want reject with the path rule's text", r.Action, r.Reason)
	}
	h.wantState("m", "absent")
}

// A need that cannot be read for a path the rule allows is a failed
// load: 502 and backoff.
func TestModelPathRule_UnreadableAllowedPathBacksOff(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000)
	h.needErr["m"] = errors.New("model file unreadable")
	w := h.request("m")
	h.step(evTick{})
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	if _, on := h.c.backoffActive("m"); !on {
		t.Fatal("not backed off")
	}
	if r := h.c.dryPlan("m"); r.Action != PlanBackoff {
		t.Fatalf("plan %s %q, want backoff", r.Action, r.Reason)
	}
}

// A queued request whose profile's path is then refused by the rule (its
// need is read again in the queue pass) gets the same answer, no backoff.
func TestModelPathRule_QueuedRequestGetsTheReason(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("x", 12000)
	p := h.llama("m", 8000)
	wx := h.request("x")
	h.wantState("x", "starting")
	w := h.request("m") // x holds the node while it starts: m waits in the queue
	if h.c.entries["m"] == nil {
		t.Fatalf("m is not queued\ntrace:\n%s", strings.Join(h.trace, "\n"))
	}
	p.Model = "../a.gguf"
	h.needErr["m"] = errors.New(`model file of profile "m": model path "../a.gguf" has a ".." part: it would leave models_dir`)
	delete(h.c.needs_, "m")
	h.step(evTick{})
	e := h.failed(w, http.StatusServiceUnavailable, ReasonScriptRefused)
	if e.Message != `profile m: model path "../a.gguf" has a ".." part: it would leave models_dir` {
		t.Fatalf("message %q", e.Message)
	}
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile is backed off")
	}
	_ = wx
}
