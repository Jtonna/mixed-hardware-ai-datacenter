package llama

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
)

// Log line formats at llama.cpp 330f0189c9fc71ef631f40211660a87d99251cc1
// (all LLAMA_LOG_INFO, printed only at -lv 4 or more, which BuildArgs always
// passes, see LlamaLogVerbosity; %s is a buffer or buffer-type name; real
// lines also carry a "0.01.119.248 I " timestamp/level prefix):
//
//	src/llama-model.cpp:2109        "%s: %12s model buffer size = %8.2f MiB\n"
//	src/llama-kv-cache.cpp:279      "%s: %10s KV buffer size = %8.2f MiB\n"
//	src/llama-context.cpp:918       "%s: %10s compute buffer size = %8.2f MiB\n"
//
// Not counted: "output buffer size" (llama-context.cpp:530), "rotation buffer
// size" (llama-kv-cache.cpp:411), "RS buffer size" (llama-memory-recurrent.cpp:122),
// and the DEBUG/WARN "compute buffer size is/of ..." comparison lines
// (llama-context.cpp:651,654), which have no '='.
//
// The name is ggml_backend_buffer_name / ggml_backend_buft_name. For a local
// GPU it is the device name ("CUDA0"). For an RPC device it is
// "RPC<k>[<endpoint>]" where k is the device's index within ITS OWN server
// (ggml-rpc.cpp:1327, 1357), not the global RPC<n> name that --device uses,
// so with two workers both appear as "RPC0[...]" and only the endpoint tells
// them apart. Host buffers are "CPU", "CPU_Mapped", "CUDA_Host", ...
//
// Model and KV lines are distinct allocations and are summed per name.
// Compute lines are not: llama.cpp prints a full set of them each time a
// scheduler (re)reserves its graph ("sched_reserve: reserving ..." then one
// compute line per buffer, then "reserve took ..."), and the new reservation
// replaces that scheduler's previous one. With MTP speculative decoding there
// are two llama_contexts (target and draft, each starting with
// "constructing llama_context" and each with its own scheduler), and the
// target re-reserves after the draft exists. So compute lines are grouped
// into reserve rounds and each round is assigned to a scheduler:
//
//   - A round opens at "reserving ...", or implicitly at a compute line when
//     none is open (older builds and fakellama print no such line). It
//     closes at "reserve took", at the next "reserving ...", at
//     "constructing llama_context", or when a compute line repeats a buffer
//     name already in the round.
//   - "constructing llama_context" starts a new context; lines before any
//     such line belong to an implicit context 0.
//   - A closed round is the first round (first scheduler) of the current,
//     most recent, context if that context has none yet; otherwise it
//     belongs to the scheduler, in the most recent context having one, whose
//     first round had the same set of buffer names; failing that it is a new
//     scheduler of the current context.
//   - Within a scheduler each buffer's figure is the max over its rounds; a
//     buffer's ComputeMiB is the sum over schedulers.
//
// Snapshot also counts the open round (on a copy, state is not changed),
// since the scheduler self-check can read mid-load: it is placed as a closed
// round would be, except that it may match a scheduler whose names include
// all of its names so far.
//
// Known limit: on a single-device load where target and draft have the same
// buffer set, the target's re-reserve matches the draft scheduler (the more
// recent) and is folded into it by max, so the total can undercount by the
// target's growth between its rounds (tens of KiB in practice, where the
// draft's figure is the larger; were the target's re-reserve the larger it
// would replace the draft's figure instead).
var bufferLineRE = regexp.MustCompile(`(\S+)\s+(model|KV|compute) buffer size\s*=\s*([0-9]+(?:\.[0-9]+)?) MiB`)

// Host-process memory lines (llama.cpp a01665d30de2):
//
//	src/llama-memory-recurrent.cpp   "llama_memory_recurrent: size = %7.2f MiB (...)" (all recurrent cells, at load)
//	tools/server/server-context.cpp  "created context checkpoint %d of %d (..., size = %.3f MiB)" (2727-2730)
//	                                 "erasing old context checkpoint (..., size = %.3f MiB)" (2689),
//	                                 "erasing context checkpoint too close to an earlier one (...)" (2676),
//	                                 "erased invalidated context checkpoint (...)" (4247)
var (
	recurrentSizeRE = regexp.MustCompile(`llama_memory_recurrent: size\s*=\s*([0-9]+(?:\.[0-9]+)?) MiB`)
	ckptSizeRE      = regexp.MustCompile(`created context checkpoint \d+ of \d+ \(.*size = ([0-9]+(?:\.[0-9]+)?) MiB`)
)

// LoadLog accumulates buffer sizes from a child's log output. Feed it
// complete lines; it ignores everything else. Safe for concurrent use.
type LoadLog struct {
	mu    sync.Mutex
	index map[string]int
	devs  []engine.DeviceMem // ComputeMiB is left 0 here; Snapshot fills it from ctxs and open
	host  engine.HostMem

	ctxs []*loadCtx // contexts seen, oldest first; ctxs[0] is the implicit one
	open *round     // the reserve round being read, nil when none is open
}

// loadCtx is one llama_context and the schedulers that reserved in it.
type loadCtx struct{ scheds []*sched }

// sched is one scheduler: the buffer names of its first round and, per name,
// the largest compute figure over its rounds.
type sched struct {
	set     string // sorted names of the first round, the matching key
	compute map[string]float64
}

// round is the compute lines of one reservation, in order.
type round struct {
	names []string
	mib   map[string]float64
}

func newRound() *round { return &round{mib: map[string]float64{}} }

func (r *round) key() string {
	n := append([]string(nil), r.names...)
	sort.Strings(n)
	return strings.Join(n, "\x00")
}

// NewLoadLog returns an empty LoadLog.
func NewLoadLog() *LoadLog {
	return &LoadLog{index: map[string]int{}, ctxs: []*loadCtx{{}}}
}

// Feed examines one line of output.
func (l *LoadLog) Feed(line string) {
	if strings.Contains(line, "context checkpoint") || strings.Contains(line, "llama_memory_recurrent: size") {
		l.feedHost(line)
		return
	}
	switch {
	case strings.Contains(line, "constructing llama_context"):
		l.mu.Lock()
		defer supervise.Unlocked("instance", l.mu.Unlock)
		l.closeRound()
		l.ctxs = append(l.ctxs, &loadCtx{})
		return
	case strings.Contains(line, "reserving ..."):
		l.mu.Lock()
		defer supervise.Unlocked("instance", l.mu.Unlock)
		l.closeRound()
		l.open = newRound()
		return
	case strings.Contains(line, "reserve took"):
		l.mu.Lock()
		defer supervise.Unlocked("instance", l.mu.Unlock)
		l.closeRound()
		return
	}
	if !strings.Contains(line, "buffer size") {
		return
	}
	m := bufferLineRE.FindStringSubmatch(line)
	if m == nil {
		return
	}
	mib, err := strconv.ParseFloat(m[3], 64)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer supervise.Unlocked("instance", l.mu.Unlock)
	i, ok := l.index[m[1]]
	if !ok {
		i = len(l.devs)
		l.index[m[1]] = i
		l.devs = append(l.devs, engine.DeviceMem{Name: m[1], Host: isHostBuffer(m[1])})
	}
	switch m[2] {
	case "model":
		l.devs[i].ModelMiB += mib
	case "KV":
		l.devs[i].KVMiB += mib
	case "compute":
		if l.open != nil {
			if _, dup := l.open.mib[m[1]]; dup {
				l.closeRound()
			}
		}
		if l.open == nil {
			l.open = newRound()
		}
		l.open.names = append(l.open.names, m[1])
		l.open.mib[m[1]] = mib
	}
}

// closeRound assigns the open round, if any, to its scheduler. Call with
// l.mu held.
func (l *LoadLog) closeRound() {
	r := l.open
	l.open = nil
	if r == nil || len(r.names) == 0 {
		return
	}
	if s := l.place(r, false); s != nil {
		for n, v := range r.mib {
			s.compute[n] = max(s.compute[n], v)
		}
		return
	}
	s := &sched{set: r.key(), compute: map[string]float64{}}
	for n, v := range r.mib {
		s.compute[n] = v
	}
	cur := l.ctxs[len(l.ctxs)-1]
	cur.scheds = append(cur.scheds, s)
}

// place returns the scheduler round r belongs to, or nil when r starts a new
// scheduler of the current context (the rule above bufferLineRE). With
// partial, r is an unfinished round and also matches a scheduler whose names
// include all of r's. It does not change l. Call with l.mu held.
func (l *LoadLog) place(r *round, partial bool) *sched {
	if len(l.ctxs[len(l.ctxs)-1].scheds) == 0 {
		return nil
	}
	key := r.key()
	for c := len(l.ctxs) - 1; c >= 0; c-- {
		for _, s := range l.ctxs[c].scheds {
			if s.set == key || (partial && containsAll(s.compute, r.names)) {
				return s
			}
		}
	}
	return nil
}

func containsAll(m map[string]float64, names []string) bool {
	for _, n := range names {
		if _, ok := m[n]; !ok {
			return false
		}
	}
	return true
}

// feedHost reads a host-memory line (engine.HostMem).
func (l *LoadLog) feedHost(line string) {
	l.mu.Lock()
	defer supervise.Unlocked("instance", l.mu.Unlock)
	h := &l.host
	switch {
	case strings.Contains(line, "created context checkpoint"):
		if m := ckptSizeRE.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				h.CheckpointMiB = v
				h.LargestCheckpointMiB = max(h.LargestCheckpointMiB, v)
			}
		}
		h.CheckpointsCreated++
		h.CheckpointsHeld++
	case strings.Contains(line, "erasing old context checkpoint"), strings.Contains(line, "erasing context checkpoint"),
		strings.Contains(line, "erased invalidated context checkpoint"):
		h.CheckpointsHeld = max(h.CheckpointsHeld-1, 0)
	default:
		if m := recurrentSizeRE.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				h.RecurrentMiB = v
			}
		}
	}
}

// Snapshot returns a copy of the current totals.
func (l *LoadLog) Snapshot() engine.LoadStats {
	l.mu.Lock()
	defer supervise.Unlocked("instance", l.mu.Unlock)
	devs := append([]engine.DeviceMem(nil), l.devs...)
	// The open round is placed as closeRound would place it, on the side.
	var into *sched
	if l.open != nil && len(l.open.names) > 0 {
		into = l.place(l.open, true)
	}
	compute := map[string]float64{}
	for _, c := range l.ctxs {
		for _, s := range c.scheds {
			for n, v := range s.compute {
				if s == into {
					v = max(v, l.open.mib[n])
				}
				compute[n] += v
			}
		}
	}
	if l.open != nil && into == nil {
		for n, v := range l.open.mib {
			compute[n] += v
		}
	}
	for i := range devs {
		devs[i].ComputeMiB = compute[devs[i].Name]
	}
	return engine.LoadStats{Devices: devs, HostMem: l.host}
}

func isHostBuffer(name string) bool {
	return strings.HasPrefix(name, "CPU") || strings.HasSuffix(name, "_Host")
}
