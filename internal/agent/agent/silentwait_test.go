package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/devices"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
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

// A device read whose llama-server cannot be made to exit (the runner gives
// up on it and returns devices.ErrAbandoned) is named in programs_error, and
// programs_status keeps saying so after the read has returned: the node
// stays ready with no device figure (CR-9), and no new read starts.
func TestAbandonedDeviceReadIsReported(t *testing.T) {
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			return nil, fmt.Errorf("%w (pid 4242, still running 10s after it was killed)", devices.ErrAbandoned)
		}
		d.DevicesStuck = func() bool { return true } // the process never exits here
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "programs_error and programs_status say the read was abandoned", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError != nil && strings.Contains(*hb.ProgramsError, "device read abandoned: process did not exit") &&
			strings.Contains(hb.ProgramsStatus, "device read abandoned") && len(hb.Devices) == 0
	})
}

// S-3: llama-server printed its device list, then hung in the driver's
// teardown and was abandoned. The node gets the devices it listed, with no
// programs_error, and programs_status says the process is stuck.
func TestAbandonedDeviceReadKeepsItsList(t *testing.T) {
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			return []byte(devicesOut), fmt.Errorf("%w (pid 4242, still running 10s after it was killed)", devices.ErrAbandoned)
		}
		d.DevicesStuck = func() bool { return true }
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "the listed devices are kept and the abandon is in programs_status only", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError == nil && strings.Contains(hb.ProgramsStatus, "device read abandoned") &&
			len(hb.Devices) == 1 && hb.Devices[0].TotalMiB == 14336
	})
}

// S-2: once the abandoned llama-server is reaped at last, the devices are
// read again (on the next heartbeat tick), so the node does not wait for a
// launch to exit: the device figure comes back, and programs_error and
// programs_status are cleared. While it is stuck, no read is started.
func TestAbandonedDeviceReadIsReadAgainOnceReaped(t *testing.T) {
	var stuck atomic.Bool
	var reads atomic.Int32
	stuck.Store(true)
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			if reads.Add(1) == 1 {
				return nil, fmt.Errorf("%w (pid 4242, still running 10s after it was killed)", devices.ErrAbandoned)
			}
			return []byte(devicesOut), nil
		}
		d.DevicesStuck = stuck.Load
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "the abandoned read is reported", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError != nil && strings.Contains(hb.ProgramsStatus, "device read abandoned") && len(hb.Devices) == 0
	})
	n := e.pl.nBeats()
	agenttest.Eventually(t, 20*time.Second, "three more heartbeats", func() bool { return e.pl.nBeats() >= n+3 })
	if r := reads.Load(); r != 1 {
		t.Fatalf("%d device reads while the process is stuck, want 1", r)
	}
	stuck.Store(false) // reaped
	agenttest.Eventually(t, 20*time.Second, "devices read again, programs_error and programs_status cleared", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError == nil && hb.ProgramsStatus == "" && len(hb.Devices) == 1 && hb.Devices[0].TotalMiB == 14336
	})
	if r := reads.Load(); r != 2 {
		t.Errorf("%d device reads, want 2 (the abandoned one and one after the reap)", r)
	}
}

// S2-1: the stuck process is reaped while a launch exists. No re-read starts
// beside the launch (a second llama-server --list-devices next to a loading
// or running model); once the launch has exited the devices are read again
// once (afterLaunchExit), not twice.
func TestReapDuringALaunchReadsOnceAfterIt(t *testing.T) {
	var stuck atomic.Bool
	var reads atomic.Int32
	stuck.Store(true)
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			if reads.Add(1) == 1 {
				return nil, fmt.Errorf("%w (pid 4242, still running 10s after it was killed)", devices.ErrAbandoned)
			}
			return []byte(devicesOut), nil
		}
		d.DevicesStuck = stuck.Load
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "the abandoned read is reported", func() bool {
		return strings.Contains(e.pl.lastBeat().ProgramsStatus, "device read abandoned")
	})
	if w := e.do("POST", "/launch", launchReq("ln-1"), fromPotluck); w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var st agentproto.LaunchState
	agenttest.Eventually(t, 20*time.Second, "the launch is ready", func() bool {
		json.Unmarshal(e.do("GET", "/launch", nil, fromPotluck).Body.Bytes(), &st)
		return st.State == "ready"
	})
	stuck.Store(false) // reaped while the launch runs
	n := e.pl.nBeats()
	agenttest.Eventually(t, 20*time.Second, "ten more heartbeats", func() bool { return e.pl.nBeats() >= n+10 })
	if r := reads.Load(); r != 1 {
		t.Fatalf("%d device reads while a launch exists, want 1 (no re-read beside the launch)", r)
	}
	if w := e.do("DELETE", "/launch/ln-1?force=1", nil, fromPotluck); w.Code >= 300 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	agenttest.Eventually(t, 20*time.Second, "devices read again after the launch, status cleared", func() bool {
		hb := e.pl.lastBeat()
		return hb.ProgramsError == nil && hb.ProgramsStatus == "" && len(hb.Devices) == 1
	})
	n = e.pl.nBeats()
	agenttest.Eventually(t, 20*time.Second, "ten more heartbeats", func() bool { return e.pl.nBeats() >= n+10 })
	if r := reads.Load(); r != 2 {
		t.Errorf("%d device reads, want 2 (the abandoned one, and one after the launch)", r)
	}
}

// Nit 1: while the devices are read again after an abandoned read (that
// read may hang as well, up to the read's time limit and the kill's grace),
// a POST /launch is refused at once with reading_devices instead of
// waiting behind it past Potluck's 30 s bound.
func TestLaunchDuringAReReadIsRefusedAtOnce(t *testing.T) {
	var stuck atomic.Bool
	var reads atomic.Int32
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	stuck.Store(true)
	e := newTenvWith(t, func(o *Options, d *Deps) {
		d.DevicesRun = func(ctx context.Context, path string, args, env []string) ([]byte, error) {
			switch reads.Add(1) {
			case 1:
				return nil, fmt.Errorf("%w (pid 4242, still running 10s after it was killed)", devices.ErrAbandoned)
			case 2:
				select { // the re-read hangs too
				case <-hang:
				case <-ctx.Done():
				}
			}
			return []byte(devicesOut), nil
		}
		d.DevicesStuck = stuck.Load
	})
	e.start()
	e.waitReady()
	agenttest.Eventually(t, 20*time.Second, "the abandoned read is reported", func() bool {
		return strings.Contains(e.pl.lastBeat().ProgramsStatus, "device read abandoned")
	})
	stuck.Store(false) // reaped: the next tick reads again, and that read hangs
	agenttest.Eventually(t, 20*time.Second, "the re-read runs", func() bool { return reads.Load() == 2 })
	start := time.Now()
	w := e.do("POST", "/launch", launchReq("ln-1"), fromPotluck)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the launch waited %s behind the re-read", d)
	}
	var ref agentproto.LaunchRefusal
	json.Unmarshal(w.Body.Bytes(), &ref)
	if w.Code != 409 || ref.Reason != agentproto.ReasonReadingDevices || !strings.Contains(ref.Message, "reading the devices") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
