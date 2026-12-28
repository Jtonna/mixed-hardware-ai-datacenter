//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"testing"
)

// The cap a call asks for is the tool's RLIMIT_DATA, soft and hard.
func TestProbe_MemoryCapIsTheToolsLimit(t *testing.T) {
	_, ph := probeStore(t, nil, nil)
	ph.deps.Sandbox.MemoryMaxMiB = 4096
	out, err := ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"id"}, 3000, 0)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if l := limitOf(t, m, "data"); l[0] != 3000<<20 || l[1] != 3000<<20 {
		t.Fatalf("data limit %v, want 3000 MiB", l)
	}
	out, _ = ph.probeWith(context.Background(), "toy", "p1", probeToolName(), []string{"id"}, 0, 0)
	json.Unmarshal(out, &m)
	if l := limitOf(t, m, "data"); l[0] != DefaultProbeMemoryMiB<<20 {
		t.Fatalf("data limit without a cap %v, want the default", l)
	}
}
