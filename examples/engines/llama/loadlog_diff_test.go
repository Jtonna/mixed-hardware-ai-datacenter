package llama_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"go.starlark.net/starlark"
)

// The library's load-log reducer (load_log_reduce, Part 3 of llama.star)
// against llama.LoadLog: for every prefix of every log, the lines the
// scheduler's filter keeps with the library's LOG_MATCH, reduced by the
// library, must give exactly what LoadLog's Snapshot gives after the whole
// prefix (every line, unfiltered). The logs are the engine's recorded
// fixtures, the reserve-round cases of its tests, and seeded generated
// logs that mix every line form LoadLog reads with near misses.

// mtpRounds is the desktop MTP load of internal/engine/llama's
// loadlog_test.go, with documentation addresses.
var mtpRounds = []string{
	"2.03.650.100 I llama_context: constructing llama_context",
	"2.03.650.101 I sched_reserve: reserving ...",
	"2.03.650.102 I sched_reserve: RPC0[192.0.2.101:50052] compute buffer size =   471.30 MiB",
	"2.03.650.103 I sched_reserve: RPC0[192.0.2.114:50052] compute buffer size =   467.29 MiB",
	"2.03.650.104 I sched_reserve:        CPU compute buffer size =   180.78 MiB",
	"2.03.650.105 I sched_reserve:      CUDA0 compute buffer size =   727.80 MiB",
	"2.03.650.106 I sched_reserve: graph: nodes = 6864, splits = 4, input objects = 6, input tensors = 20",
	"2.03.650.107 I sched_reserve: reserve took 555.08 ms, sched copies = 4",
	"2.03.650.108 I common_speculative_init_result: creating MTP draft context against the target model 'x'",
	"2.03.650.109 I llama_context: constructing llama_context",
	"2.03.650.110 I llama_kv_cache:      CUDA0 KV buffer size =   136.00 MiB",
	"2.03.650.111 I llama_kv_cache:      CUDA0 KV buffer size =    34.00 MiB",
	"2.03.650.112 I sched_reserve: reserving ...",
	"2.03.650.113 I sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
	"2.03.650.114 I sched_reserve:        CPU compute buffer size =   204.63 MiB",
	"2.03.650.115 I sched_reserve: graph: nodes = 176, splits = 2, input objects = 2",
	"2.03.650.116 I sched_reserve: reserve took 40.39 ms, sched copies = 4",
	"2.03.650.117 I spec common_specu: adding speculative implementation 'draft-mtp'",
	"2.03.650.118 I h_nextn_dev_alloc:      CUDA0 h_nextn buffer size =    64.03 MiB",
	"2.03.650.119 I sched_reserve: reserving ...",
	"2.03.650.120 I sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
	"2.03.650.121 I sched_reserve:        CPU compute buffer size =   204.63 MiB",
	"2.03.650.122 I sched_reserve: reserve took 23.08 ms, sched copies = 4",
	"2.03.650.123 I srv    load_model: speculative decoding context initialized",
	"2.03.650.124 I sched_reserve: reserving ...",
	"2.03.650.125 I sched_reserve: RPC0[192.0.2.101:50052] compute buffer size =   471.30 MiB",
	"2.03.650.126 I sched_reserve:      CUDA0 compute buffer size =   727.82 MiB",
	"2.03.650.127 I sched_reserve: RPC0[192.0.2.114:50052] compute buffer size =   467.29 MiB",
	"2.03.650.128 I sched_reserve:        CPU compute buffer size =   180.79 MiB",
	"2.03.650.129 I sched_reserve: graph: nodes = 6864, splits = 4, input objects = 6",
	"2.03.650.130 I sched_reserve: reserve took 177.09 ms, sched copies = 4",
}

// roundCases are the other reserve-round and host-memory cases of the
// engine's tests (loadlog_test.go, ckptlog_test.go).
var roundCases = map[string][]string{
	"one context re-reserved twice": {
		"llama_context: constructing llama_context",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   500.00 MiB",
		"sched_reserve:        CPU compute buffer size =    20.00 MiB",
		"sched_reserve: reserve took 100.00 ms, sched copies = 4",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   510.00 MiB",
		"sched_reserve:        CPU compute buffer size =    19.00 MiB",
		"sched_reserve: reserve took 50.00 ms, sched copies = 4",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   505.00 MiB",
		"sched_reserve:        CPU compute buffer size =    21.00 MiB",
		"sched_reserve: reserve took 50.00 ms, sched copies = 4",
	},
	"old format": {
		"llama_kv_cache:      CUDA0 KV buffer size =    50.00 MiB",
		"llama_context:      CUDA0 compute buffer size =   266.00 MiB",
		"llama_context:  RPC0[192.0.2.2:50052] compute buffer size =   100.00 MiB",
		"llama_context:  CUDA_Host compute buffer size =    20.00 MiB",
		"llama_context: graph nodes  = 1000",
	},
	"single-device MTP": {
		"llama_context: constructing llama_context",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   727.80 MiB",
		"sched_reserve:        CPU compute buffer size =   180.78 MiB",
		"sched_reserve: reserve took 500.00 ms, sched copies = 4",
		"llama_context: constructing llama_context",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
		"sched_reserve:        CPU compute buffer size =   204.63 MiB",
		"sched_reserve: reserve took 40.00 ms, sched copies = 4",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   738.26 MiB",
		"sched_reserve:        CPU compute buffer size =   204.63 MiB",
		"sched_reserve: reserve took 20.00 ms, sched copies = 4",
		"sched_reserve: reserving ...",
		"sched_reserve:      CUDA0 compute buffer size =   727.82 MiB",
		"sched_reserve:        CPU compute buffer size =   180.79 MiB",
		"sched_reserve: reserve took 170.00 ms, sched copies = 4",
	},
	"recurrent and checkpoints": {
		"0.01.119.248 I llama_memory_recurrent:        CPU RS buffer size =    50.25 MiB",
		"0.01.119.249 I llama_memory_recurrent: size =   50.25 MiB (     1 cells,  32 layers,  1 seqs), R (f32):    2.25 MiB, S (f32):   48.00 MiB",
		"1.00.000.000 I slot update_slots: id  0 | task 0 | created context checkpoint 1 of 32 (pos_min = 699, pos_max = 699, n_tokens = 700, size = 50.251 MiB)",
		"1.00.000.001 I slot update_slots: id  0 | task 1 | created context checkpoint 2 of 32 (pos_min = 1399, pos_max = 1399, n_tokens = 1400, size = 50.251 MiB)",
		"1.00.000.002 I slot update_slots: id  0 | task 2 | created context checkpoint 3 of 32 (pos_min = 2099, pos_max = 2099, n_tokens = 2100, size = 50.251 MiB)",
		"1.00.000.003 W slot update_slots: id  0 | task 3 | erasing old context checkpoint (pos_min = 699, pos_max = 699, n_tokens = 700, size = 50.251 MiB)",
		"1.00.000.004 I slot update_slots: id  0 | task 4 | erased invalidated context checkpoint (pos_min = 2099, pos_max = 2099, n_tokens = 2100, n_swa = 0, size = 50.251 MiB)",
		"1.00.000.005 I slot update_slots: id  0 | task 4 | restored context checkpoint (pos_min = 1399, pos_max = 1399, n_tokens = 1400, n_past = 1400, size = 50.251 MiB)",
		"1.00.000.006 I slot update_slots: id  0 | task 5 | erasing context checkpoint too close to an earlier one (pos_min = 1399)",
	},
	"window checkpoints": {
		"1.00.000.000 I slot update_slots: id  0 | task 0 | created context checkpoint 1 of 32 (pos_min = 0, pos_max = 40, n_tokens = 41, size = 12.500 MiB)",
		"1.00.000.001 I slot update_slots: id  0 | task 1 | created context checkpoint 2 of 32 (pos_min = 0, pos_max = 1999, n_tokens = 2000, size = 320.013 MiB)",
		"1.00.000.002 I slot update_slots: id  0 | task 2 | created context checkpoint 1 of 32 (pos_min = 0, pos_max = 300, n_tokens = 301, size = 94.000 MiB)",
	},
}

// fixtureLogs are the engine's recorded load logs.
func fixtureLogs(t *testing.T) map[string][]string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "internal", "engine", "llama", "testdata")
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil || len(paths) < 4 {
		t.Fatalf("fixture logs in %s: %v (%d)", dir, err, len(paths))
	}
	out := map[string][]string{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	}
	return out
}

// generatedLog is a seeded log of every line form LoadLog reads, near
// misses (no space before the kind, a bad number, "output buffer", tabs,
// "size=" without spaces, two figures on one line) and noise.
func generatedLog(r *rand.Rand, n int) []string {
	names := []string{"CUDA0", "CUDA1", "CPU", "CPU_Mapped", "CUDA_Host", "Vulkan0", "RPC0[192.0.2.10:50052]", "RPC0[192.0.2.11:50052]", "RPC1[192.0.2.12:50052]"}
	kinds := []string{"model", "KV", "compute", "compute", "compute"}
	num := func() string {
		switch r.IntN(6) {
		case 0:
			return fmt.Sprintf("%d", r.IntN(5000))
		case 1:
			return fmt.Sprintf("%d.%d", r.IntN(5000), r.IntN(10))
		default:
			return fmt.Sprintf("%.2f", r.Float64()*8000)
		}
	}
	pre := func() string {
		if r.IntN(2) == 0 {
			return fmt.Sprintf("%d.%02d.%03d.%03d I ", r.IntN(10), r.IntN(60), r.IntN(1000), r.IntN(1000))
		}
		return ""
	}
	var out []string
	for i := 0; i < n; i++ {
		name, kind := names[r.IntN(len(names))], kinds[r.IntN(len(kinds))]
		var l string
		switch r.IntN(24) {
		case 0, 1:
			l = "llama_context: constructing llama_context"
		case 2, 3:
			l = "sched_reserve: reserving ..."
		case 4, 5:
			l = fmt.Sprintf("sched_reserve: reserve took %s ms, sched copies = 4", num())
		case 6:
			l = fmt.Sprintf("load_tensors: %s%s buffer size = %s MiB", name, kind, num()) // no space before the kind
		case 7:
			l = fmt.Sprintf("llama_context: %s output buffer size = %s MiB", name, num())
		case 8:
			l = fmt.Sprintf("x:\t%s\t%s buffer size\t=\t%s MiB", name, kind, num()) // tabs
		case 9:
			l = fmt.Sprintf("x: %s %s buffer size=%s MiB", name, kind, num()) // no spaces around =
		case 10:
			l = fmt.Sprintf("x: %s %s buffer size = %s. MiB", name, kind, num()) // a bad number
		case 11:
			l = fmt.Sprintf("x: %s %s buffer size = %sMiB, %s %s buffer size = %s MiB", name, kind, num(), names[r.IntN(len(names))], kind, num())
		case 12:
			l = fmt.Sprintf("slot update_slots: id  0 | task %d | created context checkpoint %d of 32 (pos_min = 0, n_tokens = %d, size = %s MiB)", i, r.IntN(9)+1, r.IntN(9000), num())
		case 13:
			l = fmt.Sprintf("slot update_slots: id  0 | created context checkpoint %d of 32 (size = %s MiB, size = %s MiB)", r.IntN(9)+1, num(), num())
		case 14:
			l = "slot update_slots: created context checkpoint x of 32 (size = 1.0 MiB)" // no number
		case 15:
			l = "slot update_slots: erasing old context checkpoint (size = 1.0 MiB)"
		case 16:
			l = "slot update_slots: erased invalidated context checkpoint (size = 1.0 MiB)"
		case 17:
			l = fmt.Sprintf("llama_memory_recurrent: size = %s MiB (1 cells)", num())
		case 18:
			l = fmt.Sprintf("llama_memory_recurrent:        CPU RS buffer size = %s MiB", num())
		case 19:
			l = "print_info: some noise = 12 MiB"
		default:
			l = fmt.Sprintf("x: %s %s buffer size = %s MiB", name, kind, num())
		}
		out = append(out, pre()+l)
	}
	return out
}

// goSnapshot is LoadLog's Snapshot after lines, as the library's dict.
func goSnapshot(lines []string) map[string]any {
	l := llama.NewLoadLog()
	for _, s := range lines {
		l.Feed(s)
	}
	s := l.Snapshot()
	return statsDict(s)
}

func statsDict(s engine.LoadStats) map[string]any {
	devs := []any{}
	for _, d := range s.Devices {
		devs = append(devs, map[string]any{"name": d.Name, "host": d.Host, "model_mib": d.ModelMiB, "kv_mib": d.KVMiB, "compute_mib": d.ComputeMiB})
	}
	h := s.HostMem
	return map[string]any{"devices": devs, "host_mem": map[string]any{"recurrent_mib": h.RecurrentMiB, "checkpoint_mib": h.CheckpointMiB,
		"checkpoints_created": int64(h.CheckpointsCreated), "checkpoints_held": int64(h.CheckpointsHeld), "largest_checkpoint_mib": h.LargestCheckpointMiB}}
}

// libFilter is the scheduler's log filter with the library's LOG_MATCH.
func libFilter(t *testing.T, g starlark.StringDict) []*regexp.Regexp {
	t.Helper()
	var pats []string
	for _, p := range goOf(g["LOG_MATCH"]).([]any) {
		pats = append(pats, p.(string))
	}
	res, err := script.CompileLogMatch(pats)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func filtered(pats []*regexp.Regexp, lines []string) []string {
	f := measure.NewFilter(pats)
	for _, l := range lines {
		f.Feed(l)
	}
	out, _ := f.Take()
	return out
}

func TestLoadLogReduceMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	pats := libFilter(t, g)
	logs := fixtureLogs(t)
	logs["mtp rounds"] = mtpRounds
	for k, v := range roundCases {
		logs[k] = v
	}
	r := rand.New(rand.NewPCG(5, 2026))
	for i := 0; i < 150; i++ {
		logs[fmt.Sprintf("generated-%03d", i)] = generatedLog(r, 10+r.IntN(70))
	}
	names := make([]string, 0, len(logs))
	for n := range logs {
		names = append(names, n)
	}
	sort.Strings(names)
	var d diffs
	prefixes := 0
	for _, name := range names {
		lines := logs[name]
		for k := 0; k <= len(lines); k++ {
			prefixes++
			want := goSnapshot(lines[:k])
			kept := filtered(pats, lines[:k])
			got := callGo(t, g, th, "load_log_reduce", kept).(map[string]any)
			where := fmt.Sprintf("%s[:%d]", name, k)
			wd, gd := want["devices"].([]any), got["devices"].([]any)
			d.check(where, "device count", len(wd), len(gd))
			for i := 0; i < min(len(wd), len(gd)); i++ {
				w, g := wd[i].(map[string]any), gd[i].(map[string]any)
				for _, f := range []string{"name", "host", "model_mib", "kv_mib", "compute_mib"} {
					d.check(fmt.Sprintf("%s device %d", where, i), f, w[f], g[f])
				}
			}
			wh, gh := want["host_mem"].(map[string]any), got["host_mem"].(map[string]any)
			for _, f := range []string{"recurrent_mib", "checkpoint_mib", "checkpoints_created", "checkpoints_held", "largest_checkpoint_mib"} {
				d.check(where+" host_mem", f, wh[f], gh[f])
			}
		}
	}
	t.Logf("%d logs, %d prefixes", len(logs), prefixes)
	// The floor: what the committed inputs give today (the fixtures, the
	// cases and the seeded logs), so a shrunk input fails.
	d.report(t, 200000)
}

// The device total and the self-check against Go's figures.
func TestLoggedTotalAndSelfCheck(t *testing.T) {
	g, th := loadLib(t)
	var d diffs
	logs := fixtureLogs(t)
	logs["mtp rounds"] = mtpRounds
	for name, lines := range logs {
		l := llama.NewLoadLog()
		for _, s := range lines {
			l.Feed(s)
		}
		s := l.Snapshot()
		wantTotal := int64(ceil(s.TotalMiB()))
		red := callStar(t, g, th, "load_log_reduce", lines)
		d.check(name, "logged_device_mib", wantTotal, callGo(t, g, th, "logged_device_mib", red))
		for _, need := range []int64{wantTotal, wantTotal + 32, wantTotal - 32, wantTotal + 33, wantTotal - 33, wantTotal * 102 / 100} {
			tol := max(need/100, 32)
			diff := wantTotal - need
			wantWarn := diff > tol || -diff > tol
			got := callGo(t, g, th, "self_check", red, need).([]any)
			d.check(fmt.Sprintf("%s need %d", name, need), "warns", wantWarn, len(got) == 1)
		}
	}
	d.report(t, 30)
}

func ceil(f float64) float64 {
	f -= 1e-6
	i := float64(int64(f))
	if f > i {
		i++
	}
	return max(i, 0)
}

// learned_need never lowers the stated figure and applies the kill raise.
func TestLearnedNeed(t *testing.T) {
	g, th := loadLib(t)
	red := map[string]any{"devices": []any{map[string]any{"name": "CUDA0", "host": false, "model_mib": 5000.5, "kv_mib": 100.0, "compute_mib": 99.0}}}
	for _, c := range []struct {
		stated int64
		m      map[string]any
		want   int64
	}{
		{6000, map[string]any{}, 6000},
		{6000, map[string]any{"peak_mib": int64(5000)}, 6000}, // lower figures never lower it
		{5000, map[string]any{"peak_mib": int64(5500)}, 5500},
		{5000, map[string]any{"reduced": red}, 5200},
		{5000, map[string]any{"kills": []any{map[string]any{"device_mib": int64(5000)}}}, 5500},
		{1000, map[string]any{"kills": []any{map[string]any{"device_mib": int64(1000)}}}, 1256},
		{9000, map[string]any{"kills": []any{map[string]any{"device_mib": int64(1000)}}}, 9000},
	} {
		if got := callGo(t, g, th, "learned_need", c.stated, c.m); got != c.want {
			t.Errorf("learned_need(%d, %v) = %v, want %d", c.stated, c.m, got, c.want)
		}
	}
}

// End to end in the script runtime: a profile that loads the library,
// plans with LOG_MATCH, and reduces the largest fixture log with
// load_log_on_ready under the default step limit.
func TestOnReadyInTheRuntime(t *testing.T) {
	h := &scriptHost{eng: llamaEngine(t)}
	h.nodes = []script.NodeFacts{{ID: "n1", Name: "n1", Platform: "linux-x86_64-cuda", FreeDeviceMiB: 24000, FreeRAMMiB: 60000}}
	src := `load("@llama//llama.star", "load_log_on_ready", "LOG_MATCH", "learned_need")
on_ready = load_log_on_ready

def plan(req, fleet):
    e = engine("llama")
    m = measured("t", "n1", e)
    r = role("n1", e, program = "llama-server", args = ["--port", PORT], needs = mem(device_mib = learned_need(4000, m)))
    return plan([r], api = "chat", log_match = LOG_MATCH, measure_key = "t")
`
	p, err := script.Run(context.Background(), src, script.Request{}, h, script.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	pats, err := script.CompileLogMatch(p.LogMatch)
	if err != nil {
		t.Fatal(err)
	}
	var biggest []string
	for _, l := range fixtureLogs(t) {
		if len(l) > len(biggest) {
			biggest = l
		}
	}
	lines := append(append([]string{}, biggest...), mtpRounds...)
	res, err := script.Reduce(context.Background(), src, script.Request{}, h, script.Limits{}, filtered(pats, lines), script.Need{DeviceMiB: 4000}, script.ReduceInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.JSON), `"devices":[`) || len(res.Warnings) != 1 {
		t.Fatalf("%s %q", res.JSON, res.Warnings)
	}
}

// callStar calls a library function; arguments are Go values or Starlark
// values, maps become dicts.
func callStar(t *testing.T, g starlark.StringDict, th *starlark.Thread, name string, args ...any) starlark.Value {
	t.Helper()
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		sargs[i] = starOf(a)
	}
	v, err := starlark.Call(th, g[name], sargs, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return v
}

// callGo is callStar with the result as Go values, dicts as maps.
func callGo(t *testing.T, g starlark.StringDict, th *starlark.Thread, name string, args ...any) any {
	t.Helper()
	return goOf(callStar(t, g, th, name, args...))
}

func starOf(v any) starlark.Value {
	switch x := v.(type) {
	case starlark.Value:
		return x
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := starlark.NewDict(len(x))
		for _, k := range keys {
			_ = d.SetKey(starlark.String(k), starOf(x[k]))
		}
		return d
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			l[i] = starOf(e)
		}
		return starlark.NewList(l)
	}
	return toStar(v)
}

func goOf(v starlark.Value) any {
	switch x := v.(type) {
	case *starlark.Dict:
		m := map[string]any{}
		for _, it := range x.Items() {
			m[string(it[0].(starlark.String))] = goOf(it[1])
		}
		return m
	case *starlark.List:
		out := make([]any, x.Len())
		for i := range out {
			out[i] = goOf(x.Index(i))
		}
		return out
	case starlark.Tuple:
		out := make([]any, len(x))
		for i := range out {
			out[i] = goOf(x[i])
		}
		return out
	}
	return fromStar(v)
}
