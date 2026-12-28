package scheduler

import (
	"context"
	"testing"
)

// Review S3: the per-script bound of helper starts is per profile and
// script text, not per text alone: profiles that share one script do not
// share its 2 starts per window (after a restart every key runs again, and
// a third key of a shared script would wait past queue_timeout).
func TestProbeAsync_ScopeIsPerProfile(t *testing.T) {
	s, _ := asyncScheduler(t)
	ctx := withProbeScope(context.Background(), "the shared script")
	var scopes []string
	for _, p := range []string{"p", "q"} {
		h := runHost{s: s, nodes: factsA(), mayStart: true, profile: p}
		if _, pending, err := h.ProbeAsync(ctx, helperReq("a")); err != nil || pending != "starting its helpers" {
			t.Fatalf("%s: %q %v", p, pending, err)
		}
		w, ok := takeWanted(t, s)
		if !ok {
			t.Fatalf("%s did not ask", p)
		}
		scopes = append(scopes, w.scope)
		s.async.end(w.key) // as a held refusal would
	}
	if scopes[0] == scopes[1] {
		t.Fatalf("two profiles of one script share the scope %q", scopes[0])
	}
	h, _ := scriptHarness(t)
	for i := 0; i < helperScopeMax; i++ {
		for j, sc := range scopes {
			n := len(h.helperRuns)
			h.step(helperWantedOn("k"+sc+string(rune('0'+i)), sc, "a"))
			if len(h.helperRuns) != n+1 {
				t.Fatalf("start %d of profile %d refused: %q", i+1, j, h.lastHeld())
			}
			h.step(evHelperProbed{job: h.helperRuns[n].job})
			h.passStopSeenOn("a")
		}
	}
}
