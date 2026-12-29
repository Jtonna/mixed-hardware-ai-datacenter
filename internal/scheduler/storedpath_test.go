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
// state: every request gets the 502 with the rule's text, and the profile
// is not backed off.
func TestModelPathRule_EveryRequestGetsTheReason(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("m", 8000, func(p *core.Profile) { p.Model = ".trash/0123/a.gguf" })
	// ConfigNeeds refuses the path; the fake needs provider does the same
	const want = `model file of profile "m": model path ".trash/0123/a.gguf" has a part that starts with a dot (".trash"): the dot-folders of models_dir are not for profiles`
	h.needErr["m"] = errors.New(want)
	for i := range 3 {
		w := h.request("m")
		h.step(evTick{})
		e := h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
		if e.Message != want {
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
	if n := len(h.of(history.TRequestRefused)); n != 0 {
		t.Fatalf("%d refusal events, want none (a 502 is never recorded as a refusal)", n)
	}
	r := h.c.dryPlan("m")
	if r.Action != PlanReject || r.Reason != want {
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
	const want = `model file of profile "m": model path "../a.gguf" has a ".." part: it would leave models_dir`
	h.needErr["m"] = errors.New(want)
	delete(h.c.needs_, "m")
	h.step(evTick{})
	e := h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	if e.Message != want {
		t.Fatalf("message %q", e.Message)
	}
	occ := h.of(history.TOccupiedOnly)
	if len(occ) != 1 || occ[0].Data["how"] != "refused: "+want {
		t.Fatalf("occupied cases %+v, want one refused with the rule's text", occ)
	}
	if _, on := h.c.backoffActive("m"); on {
		t.Fatal("the profile is backed off")
	}
	_ = wx
}

// In the queue pass too, a need that cannot be read for a path the rule
// allows is a failed load: 502 and backoff.
func TestModelPathRule_QueuedUnreadableAllowedPathBacksOff(t *testing.T) {
	h := newHarness(t).nodes(ps5("a", 2, 15000))
	h.llama("x", 12000)
	h.llama("m", 8000)
	h.request("x")
	h.wantState("x", "starting")
	w := h.request("m")
	if h.c.entries["m"] == nil {
		t.Fatal("m is not queued")
	}
	h.needErr["m"] = errors.New("model file unreadable")
	delete(h.c.needs_, "m")
	h.step(evTick{})
	h.failed(w, http.StatusBadGateway, ReasonLoadFailed)
	if _, on := h.c.backoffActive("m"); !on {
		t.Fatal("not backed off")
	}
	if n := len(h.of(history.TProfileBackedOff)); n != 1 {
		t.Fatalf("%d backoff events, want 1", n)
	}
}
