package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agenttest"
)

// A device read that fails with anything but an empty list (here the
// program cannot run at all) keeps programs_ready false and says why in
// programs_error; it is read again, and a good read clears both. Before, such
// an error was only logged and the node became ready with no devices.
func TestDeviceReadErrorIsReportedNotReady(t *testing.T) {
	var broken atomic.Bool
	broken.Store(true)
	e := newTenvWith(t, func(o *Options, d *Deps) {
		next := d.DevicesRun
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			if broken.Load() {
				return []byte("error while loading shared libraries: libcuda.so.1"), errors.New("exit status 127")
			}
			return next(ctx, path, args, env)
		}
	})
	e.start()
	agenttest.Eventually(t, 20*time.Second, "programs_error says the device read failed", func() bool {
		if e.pl.nBeats() == 0 {
			return false
		}
		hb := e.pl.lastBeat()
		return !hb.ProgramsReady && hb.ProgramsError != nil && strings.Contains(*hb.ProgramsError, "devices:") &&
			strings.Contains(*hb.ProgramsError, "exit status 127")
	})
	broken.Store(false)
	e.waitReady()
	if hb := e.pl.lastBeat(); hb.ProgramsError != nil || len(hb.Devices) != 1 {
		t.Fatalf("%+v", hb)
	}
}

// A device read that does not finish (llama-server hangs before it prints
// the list) is ended by the read's timeout and reported in programs_error;
// while it runs, programs_status says the devices are being read.
func TestDeviceReadTimeoutIsReported(t *testing.T) {
	var hang atomic.Bool
	hang.Store(true)
	e := newTenvWith(t, func(o *Options, d *Deps) {
		next := d.DevicesRun
		d.DevicesTimeout = 300 * time.Millisecond
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			if hang.Load() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return next(ctx, path, args, env)
		}
	})
	e.start()
	agenttest.Eventually(t, 20*time.Second, "programs_status says the devices are being read", func() bool {
		return e.pl.nBeats() > 0 && strings.Contains(e.pl.lastBeat().ProgramsStatus, "reading the devices")
	})
	agenttest.Eventually(t, 20*time.Second, "programs_error names the timeout", func() bool {
		hb := e.pl.lastBeat()
		return !hb.ProgramsReady && hb.ProgramsError != nil && strings.Contains(*hb.ProgramsError, "--list-devices did not finish in 300ms")
	})
	hang.Store(false)
	e.waitReady()
	if hb := e.pl.lastBeat(); hb.ProgramsError != nil || hb.ProgramsStatus != "" {
		t.Fatalf("after a good read: %+v", hb)
	}
}
