package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// memContainer posts a reading of the scheduler's machine with its
// container's cgroup figures: host mib available of 32,000; the container
// limited to limit MiB and holding used MiB (limit 0 with unlimited: no
// limit; err: not read).
func (h *harness) memContainer(mib, limit, used int, unlimited bool, err string) {
	h.t.Helper()
	h.step(evLocalMem{mem: LocalMem{AvailableMiB: mib, TotalMiB: 32000, ContainerLimitMiB: limit, ContainerUsedMiB: used,
		ContainerUnlimited: unlimited, ContainerErr: err}, at: h.clk.Now()})
}

// A role on the scheduler's machine runs inside the scheduler's container:
// its budget comes from the container's cgroup memory.max less what the
// container holds, not from the host's MemAvailable alone (hardening S1).
// The host has 30,000 MiB available; the container is limited to 6,000 MiB
// and holds 2,000: the budget is 6,000 - 2,000 - 1,000 (floor) - 200 (the
// tier's headroom) = 2,800.
func TestLocalRole_BudgetFromContainerLimit(t *testing.T) {
	h := localHarness(t, 0)
	h.memContainer(30000, 6000, 2000, false, "")
	// 2,500 fits the container
	h.scripted("ok", serverShaped("a", 2500))
	if r := h.scriptReport("ok"); r.HostRoom == nil || !r.HostRoom.Fits || r.HostRoom.BudgetMiB != 2800 || !r.HostRoom.ContainerBound {
		t.Fatalf("fits the container: %s %q %+v", r.Action, r.Reason, r.HostRoom)
	}
	// 4,000 fits the host's 28,800 but not the container's 2,800: it waits,
	// and says the container's limit is why
	h.scripted("wait", serverShaped("a", 4000))
	r := h.scriptReport("wait")
	if r.Action != PlanQueue || !strings.Contains(r.Reason, "host-1 has 2,800 MiB available (the scheduler container's memory limit 6,000 MiB less 2,000 MiB it holds") {
		t.Fatalf("over the container's budget: %s %q", r.Action, r.Reason)
	}
	// 5,500 is over the container's capacity (6,000 - 1,200): never
	h.scripted("never", serverShaped("a", 5500))
	if r := h.scriptReport("never"); r.Action != PlanReject || !strings.Contains(r.Reason, "can never fit the scheduler's own machine") ||
		!strings.Contains(r.Reason, "the scheduler container's memory limit 6,000 MiB minus watchdog_floor_mib 1,000 MiB and the tier's headroom_mib 200 MiB") {
		t.Fatalf("over the container's capacity: %s %q", r.Action, r.Reason)
	}
	// fleet.local()'s free_ram_mib is the container's budget too
	if f, ok := h.c.localFacts(); !ok || f.FreeRAMMiB != 2800 {
		t.Fatalf("free_ram_mib %d, want 2800", f.FreeRAMMiB)
	}
	// the host's figure still counts when it is the smaller one
	h.advance(time.Second)
	h.memContainer(2500, 6000, 2000, false, "")
	if r := h.scriptReport("ok"); r.HostRoom == nil || r.HostRoom.Fits || r.HostRoom.BudgetMiB != 1300 || r.HostRoom.ContainerBound {
		t.Fatalf("host smaller: %+v", r.HostRoom)
	}
}

// A role is only ever held to a real, readable limit (review S1): no
// container limit ("max"), a limit that could not be read, or no reading of
// the machine at all make it wait with the reason, never start on the
// host's figure or unchecked. fleet.local() then reports free_ram_mib -1.
func TestLocalRole_UnreadableLimitWaits(t *testing.T) {
	h := localHarness(t, 0)
	h.scripted("s", serverShaped("a", 100))
	for name, c := range map[string]struct {
		post func()
		want string
	}{
		"max":     {func() { h.memContainer(30000, 0, 0, true, "") }, "the scheduler's container has no memory limit (memory.max is max)"},
		"unread":  {func() { h.memContainer(30000, 0, 0, false, "no cgroup memory controller under /sys/fs/cgroup") }, "the scheduler container's memory limit could not be read (no cgroup memory controller under /sys/fs/cgroup)"},
		"no host": {func() { h.step(evLocalMem{err: errors.New("meminfo: permission denied"), at: h.clk.Now()}) }, "the memory of the scheduler's machine is unknown"},
	} {
		h.advance(time.Second)
		c.post()
		r := h.scriptReport("s")
		if r.Action != PlanQueue || !strings.Contains(r.Reason, c.want) || !strings.Contains(r.Reason, "it will NOT start until") {
			t.Fatalf("%s: %s %q", name, r.Action, r.Reason)
		}
		local := -1
		for i, rv := range r.Script.Roles {
			if rv.Why != "" && rv.Why == r.HostRoom.Unchecked {
				local = i
			}
		}
		if r.HostRoom == nil || r.HostRoom.Unchecked == "" || local < 0 || r.Script.Roles[local].Fits || r.Script.Roles[local].FreeRAMMiB != -1 {
			t.Fatalf("%s: room %+v roles %+v", name, r.HostRoom, r.Script.Roles)
		}
		if f, ok := h.c.localFacts(); !ok || f.FreeRAMMiB != -1 {
			t.Fatalf("%s: free_ram_mib %d, want -1", name, f.FreeRAMMiB)
		}
	}
	// a real limit again: a budget
	h.advance(time.Second)
	h.memContainer(30000, 6000, 2000, false, "")
	if r := h.scriptReport("s"); r.Action != PlanStart || r.HostRoom.Unchecked != "" || r.HostRoom.BudgetMiB != 2800 {
		t.Fatalf("real limit: %s %q %+v", r.Action, r.Reason, r.HostRoom)
	}
}

// Kind llama loads hosted on the scheduler's machine keep the host's
// figure: this step changes only the roles' budget.
func TestLocalRole_ContainerLimitLeavesLlamaHostsAlone(t *testing.T) {
	h := localHarness(t, 0)
	h.memContainer(30000, 6000, 2000, false, "")
	r := h.c.localRoom("x", 4000, nil)
	if !r.Fits || r.BudgetMiB != 28800 || r.ContainerBound || r.ContainerLimitMiB != 0 || r.Unchecked != "" {
		t.Fatalf("localRoom (the llama path) %+v", r)
	}
	// and an unreadable limit does not stop them
	h.memContainer(30000, 0, 0, true, "")
	if r := h.c.localRoom("x", 4000, nil); !r.Fits || r.Unchecked != "" || r.Note != "" {
		t.Fatalf("localRoom with no container limit %+v", r)
	}
}
