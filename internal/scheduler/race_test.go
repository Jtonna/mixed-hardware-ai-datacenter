package scheduler

import "testing"

// skipUnderRace skips t in a -race build: the tool it runs needs more memory
// than the probe sandbox's cap allows under the race runtime (raceOn, race_on_test.go).
func skipUnderRace(t *testing.T) {
	t.Helper()
	if raceOn {
		t.Skip("skipped under -race: the race runtime makes the probe tool exceed the probe sandbox's memory cap (not a data race)")
	}
}
