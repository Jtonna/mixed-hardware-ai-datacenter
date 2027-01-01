package scheduler

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// The memory budget of the scheduler's own machine, for the script roles that
// run there (locallaunch.go): MemAvailable as the scheduler reads it for
// itself (Options.LocalMemory), minus watchdog_floor_mib, minus the
// headroom_mib of the tier its local node matches (0 when none). A loaded
// instance whose serving role runs there counts its role's ram_mib minus what
// its process already has resident, which is gone from MemAvailable already
// (RssAnon, Options.ProcMemory; the full ram_mib, "conservative", when that
// cannot be read), and a new role fits when that sum plus its own ram_mib is
// within the budget.
//
// When a new role does not fit, idle models hosted there are unloaded first
// (longest idle first), then it waits. A role that needs more than the
// machine's total memory minus the same margin can never fit: refused.

// LocalMem is one reading of the scheduler's machine: MemAvailable and
// MemTotal, MiB (Options.LocalMemory).
type LocalMem struct {
	AvailableMiB int
	TotalMiB     int
	// The scheduler's own container (its cgroup's memory.max and use, less
	// the inactive file cache), which bounds roles on this machine as much
	// as the host does: ContainerLimitMiB 0 with ContainerUnlimited when
	// it has no limit, ContainerErr when it could not be read.
	ContainerLimitMiB  int
	ContainerUsedMiB   int
	ContainerUnlimited bool
	ContainerErr       string
}

// localMemReading is the scheduler machine's memory, as the last
// evLocalMem said.
type localMemReading struct {
	availMiB int
	totalMiB int // kept from the last good reading: it does not move
	at       time.Time
	known    bool
	err      string
	warned   bool // the "not checked" WARN, once until a reading is known again
	// the container's figures of the same reading (LocalMem)
	ctrLimitMiB, ctrUsedMiB int
	ctrUnlimited            bool
	ctrErr                  string
}

// localMemStale: a reading older than this does not count.
const localMemStale = 60 * time.Second

// evLocalMem is one reading of the scheduler's machine and of the processes
// of the roles it hosts (startLocalMemory).
type evLocalMem struct {
	mem LocalMem
	at  time.Time
	err error
	// procs: instance iid -> its process's anonymous resident memory
	// (MiB), for the ones read this time.
	procs map[uint64]int
}

func (evLocalMem) isEvent() {}

func (c *schedCore) localMemRead(e evLocalMem) {
	for iid, mib := range e.procs {
		in := c.instByIID(iid)
		if in == nil || !localHosted(in) {
			continue
		}
		in.anonNow, in.anonAt = mib, e.at
	}
	c.changed = true // a queued request may fit now
	if e.err != nil {
		c.localMem.known, c.localMem.err = false, e.err.Error()
		return
	}
	c.localMem.availMiB, c.localMem.at, c.localMem.known, c.localMem.err, c.localMem.warned = e.mem.AvailableMiB, e.at, true, "", false
	if e.mem.TotalMiB > 0 {
		c.localMem.totalMiB = e.mem.TotalMiB
	}
	c.localMem.ctrLimitMiB, c.localMem.ctrUsedMiB = e.mem.ContainerLimitMiB, e.mem.ContainerUsedMiB
	c.localMem.ctrUnlimited, c.localMem.ctrErr = e.mem.ContainerUnlimited, e.mem.ContainerErr
}

// takenOf is what the process of in's role has resident; ok is false when
// that is not read or the reading is stale.
func (c *schedCore) takenOf(in *inst) (int, bool) {
	if in.anonAt.IsZero() || c.now.Sub(in.anonAt) > localMemStale {
		return 0, false
	}
	return max(in.anonNow, 0), true
}

// HostRoom is the budget of the scheduler's machine for one role (PlanReport).
type HostRoom struct {
	Machine string
	// Known: the machine's available memory was read (fresh). When not,
	// Note says so and nothing but Never is checked.
	Known bool
	// MemAvailableMiB as read; FloorMiB (watchdog_floor_mib) and
	// HeadroomMiB (its tier's) kept free; BudgetMiB what is left.
	MemAvailableMiB int
	ReadAt          time.Time `view:"omitempty"`
	FloorMiB        int
	HeadroomMiB     int
	BudgetMiB       int
	// MemTotalMiB and CapacityMiB (MemTotal minus the same margin): the
	// most the machine could ever give one role; Never is set when this one
	// needs more (0 when not read).
	MemTotalMiB int
	CapacityMiB int
	Never       bool
	// HeldMiB is what the loaded models hosted there may still take (Held
	// names them), ThisMiB this role's ram_mib.
	HeldMiB int
	Held    []HeldTerm
	ThisMiB int
	Fits    bool
	// Conservative names the loaded models whose growth could not be read:
	// they count at their full maximum.
	Conservative []string `view:"omitempty"`
	Note         string
	// The scheduler container's memory limit and what it holds, MiB, when
	// that limit bounds the budget (ContainerBound) or the capacity
	// (ContainerCapacity) more than the host does.
	ContainerLimitMiB int  `view:"omitempty" json:",omitempty"`
	ContainerUsedMiB  int  `view:"omitempty" json:",omitempty"`
	ContainerBound    bool `view:"omitempty" json:",omitempty"`
	ContainerCapacity bool `view:"omitempty" json:",omitempty"`
	// Unchecked: why the role cannot be held to a real,
	// readable memory limit now; it waits until it can (never starts on the
	// host's figure alone or unchecked).
	Unchecked string `view:"omitempty" json:",omitempty"`
}

// HeldTerm is one loaded role's memory on the machine: its ram_mib, what its
// process has already taken (when Measured), and MiB, what it may still take
// (counted).
type HeldTerm struct {
	Profile  string
	MaxMiB   int
	TakenMiB int
	Measured bool
	MiB      int
	Idle     bool
}

// localHosted: in's serving role runs on the scheduler's machine.
func localHosted(in *inst) bool { return in.script != nil && in.script.local }

// localRoom is the scheduler machine's budget for a load named name that
// may hold up to this MiB there, with the instances in gone left out.
func (c *schedCore) localRoom(name string, this int, gone []string) HostRoom {
	r := HostRoom{Machine: c.serverName(), ThisMiB: this, FloorMiB: max(c.cfg.Defaults.WatchdogFloorMiB, 0)}
	for _, n := range c.raw {
		if n.Local {
			r.HeadroomMiB = max(r.HeadroomMiB, n.HeadroomMiB)
		}
	}
	for _, in := range c.sortedInsts() {
		if in.prof.Name == name || slices.Contains(gone, in.prof.Name) || !localHosted(in) {
			continue
		}
		term := int(in.script.role.Needs.RAMMiB)
		if term <= 0 {
			continue
		}
		h := HeldTerm{Profile: in.prof.Name, MaxMiB: term, MiB: term, Idle: in.state == stReady && in.inFlight == 0}
		if tk, ok := c.takenOf(in); ok {
			h.Measured, h.TakenMiB = true, min(tk, h.MaxMiB)
			h.MiB = h.MaxMiB - h.TakenMiB
		} else {
			r.Conservative = append(r.Conservative, in.prof.Name)
		}
		r.Held = append(r.Held, h)
		r.HeldMiB += h.MiB
	}
	lm := c.localMem
	if lm.totalMiB > 0 {
		r.MemTotalMiB = lm.totalMiB
		r.CapacityMiB = lm.totalMiB - r.FloorMiB - r.HeadroomMiB
		r.Never = r.ThisMiB > r.CapacityMiB
	}
	switch {
	case !lm.known:
		why := "it could not be read"
		if lm.err == "" {
			why = "no reading yet"
		}
		r.Note = fmt.Sprintf("host memory not checked: available memory of %s unknown (%s)", r.Machine, why)
		return r
	case c.now.Sub(lm.at) > localMemStale:
		r.Note = fmt.Sprintf("host memory not checked: available memory of %s unknown (the last reading is %s old)", r.Machine, c.now.Sub(lm.at).Round(time.Second))
		return r
	}
	r.Known, r.MemAvailableMiB, r.ReadAt = true, lm.availMiB, lm.at
	r.BudgetMiB = lm.availMiB - r.FloorMiB - r.HeadroomMiB
	r.Fits = r.HeldMiB+r.ThisMiB <= r.BudgetMiB
	if len(r.Conservative) > 0 {
		r.Note = fmt.Sprintf("conservative: what the process of %s has already taken could not be read, so it counts at its full maximum", strings.Join(r.Conservative, ", "))
	}
	return r
}

// localRoleRoom is localRoom for a script role on the scheduler's machine:
// a role runs inside the scheduler's container, so its budget is also
// bounded by the container's cgroup memory.max less what the container
// holds (LocalMem), and its capacity by that limit, each less the same
// margin; the smaller of the host's and the container's figure counts.
// A role is only ever held to a real, readable limit: a container without
// one (memory.max "max"), a limit that could not be read, or no reading of
// the machine at all set Unchecked, and the role waits with that reason
// (a start with no limit is already refused at start: local launches are
// off). An Options.LocalMemory that reports no container figure at all
// (this package's tests; cmd/llm-scheduler always reports one of the three)
// leaves the host's figure.
func (c *schedCore) localRoleRoom(name string, this int, gone []string) HostRoom {
	r := c.localRoom(name, this, gone)
	lm := c.localMem
	unchecked := func(why string) HostRoom {
		r.Unchecked, r.Fits = why, false
		return r
	}
	if !r.Known {
		return unchecked("the memory of the scheduler's machine is unknown (" + strings.TrimPrefix(r.Note, "host memory not checked: ") + ")")
	}
	switch {
	case lm.ctrLimitMiB > 0:
		r.ContainerLimitMiB, r.ContainerUsedMiB = lm.ctrLimitMiB, lm.ctrUsedMiB
		if capMiB := lm.ctrLimitMiB - r.FloorMiB - r.HeadroomMiB; r.MemTotalMiB == 0 || capMiB < r.CapacityMiB {
			r.CapacityMiB, r.ContainerCapacity = capMiB, true
			r.Never = r.ThisMiB > r.CapacityMiB
		}
		if b := lm.ctrLimitMiB - lm.ctrUsedMiB - r.FloorMiB - r.HeadroomMiB; b < r.BudgetMiB {
			r.BudgetMiB, r.ContainerBound = b, true
			r.Fits = r.HeldMiB+r.ThisMiB <= r.BudgetMiB
		}
	case lm.ctrUnlimited:
		return unchecked("the scheduler's container has no memory limit (memory.max is max)")
	case lm.ctrErr != "":
		return unchecked("the scheduler container's memory limit could not be read (" + lm.ctrErr + ")")
	}
	return r
}

// hostVictims are the idle models hosted on the scheduler's machine that
// unloading frees enough for r, longest idle first (the remote nodes' rule);
// nil when even all of them are not enough. Unloading one frees its whole
// maximum: what it may still take leaves the sum, what it took comes back
// to MemAvailable.
func (c *schedCore) hostVictims(r HostRoom, gone []string, clock time.Duration) []string {
	var idle []*inst
	for _, in := range c.sortedInsts() {
		if slices.Contains(gone, in.prof.Name) || !localHosted(in) || in.inFlight > 0 || !c.evictable(in, clock) || in.victimOf != "" {
			continue
		}
		idle = append(idle, in)
	}
	slices.SortStableFunc(idle, func(a, b *inst) int { return a.lastUsed.Compare(b.lastUsed) })
	short := r.HeldMiB + r.ThisMiB - r.BudgetMiB
	var out []string
	for _, in := range idle {
		if short <= 0 {
			break
		}
		for _, h := range r.Held {
			if h.Profile == in.prof.Name {
				out, short = append(out, h.Profile), short-h.MaxMiB
			}
		}
	}
	if short > 0 {
		return nil
	}
	return out
}

// margin says what is kept free: "watchdog_floor_mib 1,000 MiB and the
// tier's headroom_mib 200 MiB".
func (r HostRoom) margin() string {
	kept := fmt.Sprintf("watchdog_floor_mib %s MiB", commasInt(r.FloorMiB))
	if r.HeadroomMiB > 0 {
		kept += fmt.Sprintf(" and the tier's headroom_mib %s MiB", commasInt(r.HeadroomMiB))
	}
	return kept
}

// noteNotChecked WARNs once that the scheduler machine's memory is not
// known while a plan needs it.
func (c *schedCore) noteNotChecked(r HostRoom) {
	if r.Known || c.localMem.warned {
		return
	}
	c.localMem.warned = true
	c.log.Warn("host memory not checked: the scheduler's machine's available memory is unknown; loads hosted there are not held to it", "machine", r.Machine, "err", c.localMem.err)
}

// commasInt is n with thousands separators.
func commasInt(n int) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// How often Run reads the scheduler's machine, and the change worth
// posting (a smaller move would only churn the plans).
const (
	localMemEvery = 5 * time.Second
	localMemStep  = 64
)

// startLocalMemory reads the scheduler's machine in the background
// (Options.LocalMemory) and the host processes of the models it hosts
// (Options.ProcMemory, by the pids the last snapshot lists): once now,
// then every localMemEvery. It posts the first reading, every change of
// localMemStep MiB or more (of the machine or of one process), a changed
// set of processes, every error, and a reading at least every
// localMemStale/2 so a fresh one never ages.
func (s *Scheduler) startLocalMemory() {
	read, proc := s.opts.LocalMemory, s.opts.ProcMemory
	if read == nil {
		return
	}
	// A failure restarts the reader alone: it keeps only what it last
	// posted, and a restart posts a fresh reading at once.
	s.wg.Add(1)
	supervise.Go(s.bgCtx, supervise.Spec{Name: "scheduler.local_memory", Policy: supervise.Restart, Done: s.wg.Done}, func(ctx context.Context) {
		var last LocalMem
		var lastProcs map[uint64]int
		lastAt, posted := time.Time{}, false
		for {
			m, err := read()
			procs := map[uint64]int{}
			if snap := s.snap.Load(); snap != nil && proc != nil {
				for iid, pid := range snap.hostPIDs {
					if mib, perr := proc(pid); perr == nil {
						procs[iid] = mib
					}
				}
			}
			moved := len(procs) != len(lastProcs)
			for iid, mib := range procs {
				if old, ok := lastProcs[iid]; !ok || abs(mib-old) >= localMemStep {
					moved = true
				}
			}
			now := time.Now()
			ctrMoved := abs((m.ContainerLimitMiB-m.ContainerUsedMiB)-(last.ContainerLimitMiB-last.ContainerUsedMiB)) >= localMemStep ||
				m.ContainerUnlimited != last.ContainerUnlimited || m.ContainerErr != last.ContainerErr
			if err != nil || !posted || moved || ctrMoved || abs(m.AvailableMiB-last.AvailableMiB) >= localMemStep || now.Sub(lastAt) >= localMemStale/2 {
				if !s.post(ctx, evLocalMem{mem: m, at: s.opts.Clock.Now(), err: err, procs: procs}) {
					return
				}
				posted, lastAt, lastProcs = err == nil, now, procs
				if err == nil {
					last = m
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(localMemEvery):
			}
		}
	})
}
