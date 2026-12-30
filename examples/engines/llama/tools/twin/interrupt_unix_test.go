//go:build unix

package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Ctrl-C itself: the signal, not a context a test cancels.
func TestCtrlCUnloads(t *testing.T) {
	quick(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		f, url := family(t)
		f.loadAs, f.readyAfter = "starting", 20
		f.onLoad = func() {
			if err := syscall.Kill(syscall.Getpid(), sig); err != nil {
				t.Error(err)
			}
		}
		began := time.Now()
		code, _, errs := tool(t, "test", "alpha", "--api", url, "--file", filepath.Join(t.TempDir(), "tests.jsonl"), "--apply", "--wait", "30s")
		if code != 1 || !strings.Contains(errs, "interrupted: making sure") || len(f.insts) != 0 || time.Since(began) > 20*time.Second {
			t.Fatalf("%v: exit %d, loaded %v: %s", sig, code, f.insts, errs)
		}
	}
}
