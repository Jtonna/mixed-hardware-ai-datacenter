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
// program cannot run at all) leaves the node ready with no device figure, as
// CR-9 has it (TestWouldNotFitWithNoDeviceRead), and now says why in
// programs_error. Before, the error was only in the agent's own log.
func TestDeviceReadErrorIsReported(t *testing.T) {
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			return []byte("error while loading shared libraries: libcuda.so.1"), errors.New("exit status 127")
		}
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "programs_error says the device read failed", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError != nil && strings.Contains(*hb.ProgramsError, "devices:") &&
			strings.Contains(*hb.ProgramsError, "exit status 127") && len(hb.Devices) == 0
	})
}

// A device read that does not finish (llama-server hangs before it prints
// the list) is ended by the read's timeout and named in programs_error;
// while it runs, programs_status says the devices are being read.
func TestDeviceReadTimeoutIsReported(t *testing.T) {
	var reads atomic.Int32
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesTimeout = 2 * time.Second
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			reads.Add(1)
			<-ctx.Done() // hangs until the read's time limit ends it
			return nil, ctx.Err()
		}
	})
	e.start()
	agenttest.Eventually(t, 20*time.Second, "programs_status says the devices are being read", func() bool {
		return e.pl.nBeats() > 0 && strings.Contains(e.pl.lastBeat().ProgramsStatus, "reading the devices") && !e.pl.lastBeat().ProgramsReady
	})
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "programs_error names the timeout", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError != nil && strings.Contains(*hb.ProgramsError, "--list-devices did not finish in 2s") && hb.ProgramsStatus == ""
	})
	if n := reads.Load(); n != 1 {
		t.Errorf("%d device reads, want 1", n)
	}
}
