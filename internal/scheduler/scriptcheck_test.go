package scheduler

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// countingHost counts the tools that would run.
type countingHost struct {
	script.Host
	ran int
}

func (h *countingHost) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	h.ran++
	return []byte(`{"ok":1}`), nil
}

// The check of an unsaved script runs no tool and starts no helper: it uses
// a stored answer, or says what is missing and how to get it. It leaves the
// stored answers, their order, the failures and the running keys as they
// were, so no later plan reads anything it left.
func TestScriptCheck_RunsNoToolAndLeavesNothing(t *testing.T) {
	s, ph := asyncScheduler(t)
	inner := &countingHost{Host: ph}
	shared := script.CacheProbes(inner)
	h := checkHost{runHost{s: s, shared: shared, nodes: factsA(), profile: "p"}}
	ctx := withProbeScope(context.Background(), "src")
	tool, args := probeToolName(), []string{"echo", "x"}

	// something is stored already, in an order a read must not change
	s.async.put("first", []byte(`1`))
	s.async.put("second", []byte(`2`))
	state := func() string {
		b, _ := json.Marshal([]any{s.async.done, s.async.order, s.async.running, len(s.async.held), len(s.async.notRun), len(s.async.blocked), len(ph.failed), len(s.events), inner.ran})
		return string(b)
	}
	before := state()

	if _, err := h.Probe(ctx, "toy", "p1", tool, args); err == nil || err.Error() != needsToolRun {
		t.Fatalf("a tool nobody ran: %v", err)
	}
	if _, err := h.Probe(ctx, "toy", "p1", "nosuchtool", args); err == nil || !strings.Contains(err.Error(), "is not listed") {
		t.Fatalf("a tool the build lacks: %v", err)
	}
	plain := script.ProbeRequest{Engine: "toy", Build: "p1", Tool: tool, Args: args}
	if out, pending, err := h.ProbeAsync(ctx, plain); err != nil || out != nil || pending != needsToolRun {
		t.Fatalf("wait=False: %q %q %v", out, pending, err)
	}
	waiting := plain
	waiting.Wait = true
	if _, _, err := h.ProbeAsync(ctx, waiting); err == nil || err.Error() != needsToolRun {
		t.Fatalf("wait=True: %v", err)
	}
	if out, pending, err := h.ProbeAsync(ctx, helperReq("a")); err != nil || out != nil || pending != needsHelperRun {
		t.Fatalf("helpers: %q %q %v", out, pending, err)
	}
	if after := state(); after != before {
		t.Fatalf("the check left something:\nbefore %s\nafter  %s", before, after)
	}
	for _, w := range []string{"save the profile at stage test", "run the figures step"} {
		if !strings.Contains(needsToolRun, w) || !strings.Contains(needsHelperRun, w) {
			t.Fatalf("the texts do not say %q", w)
		}
	}

	// a stored answer is used, and stays where it was in the order
	if _, err := shared.Probe(ctx, "toy", "p1", tool, args); err != nil || inner.ran != 1 {
		t.Fatalf("a saved check's run: %v, ran %d", err, inner.ran)
	}
	if out, err := h.Probe(ctx, "toy", "p1", tool, args); err != nil || string(out) != `{"ok":1}` || inner.ran != 1 {
		t.Fatalf("stored: %q %v, ran %d", out, err, inner.ran)
	}
	key, _, err := ph.asyncKey(helperReq("a"), map[string]script.NodeFacts{"a": factsA()[0]})
	if err != nil {
		t.Fatal(err)
	}
	s.async.put(key, []byte(`{"h":2}`))
	s.async.put("last", []byte(`3`))
	order := slices.Clone(s.async.order)
	if out, pending, err := h.ProbeAsync(ctx, helperReq("a")); err != nil || pending != "" || string(out) != `{"h":2}` {
		t.Fatalf("stored helpers' answer: %q %q %v", out, pending, err)
	}
	if !slices.Equal(order, s.async.order) {
		t.Fatalf("reading a stored answer moved it: %v, was %v", s.async.order, order)
	}
}
