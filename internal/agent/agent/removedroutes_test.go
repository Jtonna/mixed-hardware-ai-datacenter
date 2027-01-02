package agent

import "testing"

// The probe and cache routes are gone: a caller the agent serves gets 404,
// not a refusal of its address or of a starting agent.
func TestRemovedRoutesAnswer404(t *testing.T) {
	e := newTenv(t)
	e.start()
	e.waitReady()
	if w := e.do("GET", "/launch", nil, fromPotluck); w.Code != 200 {
		t.Fatalf("GET /launch: %d %s", w.Code, w.Body.String())
	}
	for _, r := range [][2]string{
		{"GET", "/probe"},
		{"POST", "/probe"},
		{"GET", "/probe/log"},
		{"POST", "/probe/x/lease"},
		{"DELETE", "/probe/x"},
		{"POST", "/cache/evict"},
	} {
		if w := e.do(r[0], r[1], nil, fromPotluck); w.Code != 404 {
			t.Errorf("%s %s: %d %s, want 404", r[0], r[1], w.Code, w.Body.String())
		}
	}
}
