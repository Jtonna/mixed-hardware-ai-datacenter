package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// A scheduler that does not run as root cannot drop a role to its own
// user, so a role would have everything the scheduler has (its database,
// key folder and logs): local launches are then off, with the reason, even
// with a well-formed allowlist (second-round review S2).
func TestLocalLaunch_NotRootTurnsLaunchesOff(t *testing.T) {
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+strings.Repeat("ab", 32))
	l := localLaunch(nil, enginestore.Open(t.TempDir()), t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if l.RunAs != nil {
		t.Fatalf("RunAs %+v without root", l.RunAs)
	}
	if s := l.Status(); s.On || !strings.Contains(s.Off, "the scheduler does not run as root") {
		t.Fatalf("status off %q, want the not-root reason", s.Off)
	}
}
