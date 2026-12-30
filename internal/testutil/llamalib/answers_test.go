package llamalib

import "testing"

// The library alone gives every saved answer. Nothing here asks the Go code
// the answers were compared with.
func TestSavedAnswers(t *testing.T) {
	l, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		set   string
		least int // what the committed file holds
	}{{"library", 44824}, {"scheduler", 10185}, {"planner", 2812}, {"fitparams", 492}} {
		t.Run(s.set, func(t *testing.T) {
			t.Parallel()
			calls, err := readAnswers(s.set)
			if err != nil {
				t.Fatal(err)
			}
			bad, by := 0, map[string]int{}
			for _, c := range calls {
				by[c.name]++
				if d := l.replay(c); d != "" {
					if bad++; bad <= 40 {
						t.Error(d)
					}
				}
			}
			t.Logf("%d calls %v, %d differ", len(calls), by, bad)
			if len(calls) < s.least {
				t.Fatalf("%d saved calls, want at least %d", len(calls), s.least)
			}
		})
	}
}
