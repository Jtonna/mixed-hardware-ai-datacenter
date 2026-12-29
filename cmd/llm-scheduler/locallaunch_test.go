package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// A malformed allowlist shows as malformed, not as "no engine build is
// allowed" (R4 pre-review, should-fix).
func TestLocalLaunch_MalformedAllowlistSaysSo(t *testing.T) {
	t.Setenv(scheduler.EnvLocalEngines, "llama/x@sha256:abc")
	l := localLaunch(nil, enginestore.Open(t.TempDir()), t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if s := l.Status(); s.On || !strings.Contains(s.Off, "the allowlist (LLM_SCHEDULER_LOCAL_ENGINES) is malformed: ") {
		t.Fatalf("status off %q", s.Off)
	}
}

// The roles' group may not be the probe sandbox's either, only its user
// (R4 pre-review, should-fix): local launches are then off. As root only,
// where the roles get their own user.
func TestLocalLaunch_ProbeGroupRefused(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	t.Setenv(scheduler.EnvLocalUID, "64998")
	t.Setenv(scheduler.EnvLocalGID, strconv.Itoa(64999))
	l := localLaunch(nil, enginestore.Open(t.TempDir()), t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if s := l.Status(); s.On || !strings.Contains(s.Off, "the roles' group (LLM_SCHEDULER_LOCAL_GID) is the probe sandbox's") {
		t.Fatalf("status off %q", s.Off)
	}
}
