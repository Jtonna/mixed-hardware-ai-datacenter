package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine/llama"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/history"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// The llama library's reading of the lines logged after ready (llama.star
// Part 3: load_log_on_end, checkpoint_warnings, host_memory_term) against
// the Go path that reads them while the instance serves: hostmem.go
// checkHostMemorySizes (the drift warnings, the largest checkpoint of a
// size it has no rule for) and the host-memory term the next load's
// reservation counts (hostMemoryOf, hostTermOn). The Go side runs in the
// harness with a llama instance whose child log is fed line by line with a
// step after each, as the pool feeds it; the library gets the same lines,
// those before ready through load_log_reduce (on_ready's part) and those
// after through load_log_on_end, and its result as the stored row.

const r5LibPath = "../../examples/engines/llama/lib/llama.star"

type r5Lib struct {
	g  starlark.StringDict
	th *starlark.Thread
}

func loadR5Lib(t *testing.T) r5Lib {
	t.Helper()
	src, err := os.ReadFile(r5LibPath)
	if err != nil {
		t.Fatal(err)
	}
	stub := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s is not available here", name)
		})
	}
	pre := starlark.StringDict{"BIND": starlark.String("b"), "PORT": starlark.String("p"), "KEYFILE": starlark.String("k"),
		"MODELS": starlark.String("m"), "KEY": starlark.String("k"), "ENGINE_DIR": starlark.String("e")}
	for _, n := range []string{"fail", "role", "addr", "mem", "engine", "probe", "plan", "engine_settings"} {
		pre[n] = stub(n)
	}
	pre["files"] = starlarkstruct.FromStringDict(starlark.String("files"), starlark.StringDict{"path": stub("files.path"), "stat": stub("files.stat")})
	th := &starlark.Thread{Name: "lib"}
	dialect := &syntax.FileOptions{Set: true, TopLevelControl: true}
	g, err := starlark.ExecFileOptions(dialect, th, "@llama//llama.star", src, pre)
	if err != nil {
		t.Fatal(err)
	}
	g.Freeze()
	return r5Lib{g, th}
}

// call calls name with Go values (through JSON) and returns its result
// decoded into out.
func (l r5Lib) call(t *testing.T, out any, name string, args ...any) {
	t.Helper()
	sargs := starlark.Tuple{}
	for _, a := range args {
		b, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		v, err := starlark.Call(l.th, starlarkjson.Module.Members["decode"], starlark.Tuple{starlark.String(b)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		sargs = append(sargs, v)
	}
	v, err := llamalib.CallStar(l.th, l.g, name, sargs)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	enc, err := starlark.Call(l.th, starlarkjson.Module.Members["encode"], starlark.Tuple{v}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(enc.(starlark.String)), out); err != nil {
		t.Fatal(err)
	}
}

func ckptLine(i int, mib string) string {
	return fmt.Sprintf("1.00.%03d.000 I slot update_slots: id  0 | task %d | created context checkpoint %d of 32 (pos_min = 0, pos_max = 99, n_tokens = 100, size = %s MiB)", i, i, i%32+1, mib)
}

const erasingLine = "1.00.999.000 W slot update_slots: id  0 | task 9 | erasing old context checkpoint (pos_min = 0, pos_max = 99, n_tokens = 100, size = 50.251 MiB)"

func TestR5_HostTermAndCheckpointWarningsMatchGo(t *testing.T) {
	lib := loadR5Lib(t)
	cks := map[string]estimate.Ckpt{
		"recurrent exact":      qwen4BCell,
		"recurrent unknown":    {Family: gguf.FamilyRecurrent, Unknown: true, FileBytes: 3000000000},
		"window bound":         {Family: gguf.FamilyWindowed, Estimate: true, CellBytes: 335558656, FileBytes: 7000000000}, // 320.01 MiB
		"window unknown":       {Family: gguf.FamilyWindowed, Unknown: true, FileBytes: 7000000000},
		"plain":                {Family: gguf.FamilyPlain, FileBytes: 5000000000},
		"no checkpoint family": {},
	}
	// each load: the lines before ready, then after it
	type load struct{ before, after []string }
	logs := map[string][]load{
		"none": {{}},
		"recurrent exact, checkpoints exact": {{before: []string{"0.01.119.249 I llama_memory_recurrent: size =   50.25 MiB (     1 cells,  32 layers,  1 seqs), R (f32):    2.25 MiB, S (f32):   48.00 MiB"},
			after: []string{ckptLine(1, "50.251"), ckptLine(2, "50.251"), erasingLine}}},
		"recurrent 1.5 % above":             {{before: []string{"llama_memory_recurrent: size =   51.00 MiB (     1 cells)"}, after: []string{ckptLine(1, "51.000")}}},
		"first checkpoint off, later right": {{after: []string{ckptLine(1, "60.000"), ckptLine(2, "50.251")}}},
		"window grows, two loads, the second smaller": {
			{after: []string{ckptLine(1, "12.500"), ckptLine(2, "325.500"), ckptLine(3, "94.000")}},
			{after: []string{ckptLine(1, "40.500")}},
		},
		"unknown read, then larger": {
			{after: []string{ckptLine(1, "40.500")}},
			{after: []string{ckptLine(1, "41.250"), ckptLine(2, "12.000")}},
		},
	}
	type settings struct {
		name     string
		count    bool
		extra    []string
		parallel int
	}
	sets := []settings{
		{"counted", true, nil, 1},
		{"not counted", false, nil, 1},
		{"own --ctx-checkpoints, 2 slots", false, []string{"--ctx-checkpoints", "8"}, 2},
		{"own --cache-ram", false, []string{"--cache-ram", "1024"}, 1},
	}
	var d struct {
		n     int
		diffs []string
	}
	warned, rose := 0, 0 // cases where Go warned, and where its term rose after a load
	check := func(where, what string, goV, libV any) {
		d.n++
		if fmt.Sprint(goV) != fmt.Sprint(libV) {
			d.diffs = append(d.diffs, fmt.Sprintf("%s: %s: go %v, library %v", where, what, goV, libV))
		}
	}
	for ckName, ck := range cks {
		for logName, loads := range logs {
			for _, st := range sets {
				where := fmt.Sprintf("%s / %s / %s", ckName, logName, st.name)
				h := newHarness(t).nodes(ps5("a", 2, 15000))
				h.c.needs = ckptNeeds{NeedProvider: h.c.needs, ck: ck} // Family "": no checkpoint figure at all
				h.cfg.Defaults.CountHostMemory = st.count
				h.cfg.Defaults.CtxCheckpoints = 32
				h.cfg.Defaults.NodeHostCacheRAMMiB = 512
				h.cfg.Defaults.CtxCheckpointsDevice = 0
				p := h.llama("s", 4000, func(p *core.Profile) { p.ExtraArgs, p.Parallel = st.extra, st.parallel })
				hosted := *p
				hosted.Host = core.HostNode
				pl := core.Placement{Host: "a", Nodes: []core.PlacedNode{{ID: "a"}}}
				goTerm := func() int { return h.c.hostTermOn(&hosted, pl, "a") }
				prof := map[string]any{"extra_args": append([]string{}, st.extra...), "parallel": st.parallel}
				cl := map[string]any{"ctx_checkpoints": h.cfg.Defaults.CtxCheckpoints, "cache_ram_mib": h.cfg.Defaults.CacheRAMMiB,
					"node_host_cache_ram_mib": 512, "count_host_memory": st.count}
				ckD := map[string]any{"family": string(ck.Family), "cell_mib": ck.CellMiB(), "unknown": ck.Unknown}
				args := map[string]any{"ckpt": ckD, "parallel": st.parallel}
				libTerm := func(row map[string]any) int {
					var out struct {
						CountedMiB int `json:"counted_mib"`
					}
					lib.call(t, &out, "host_memory_term", prof, cl, ckD, row, true)
					return out.CountedMiB
				}
				row := map[string]any{} // the stored row as fleet.measured() gives it
				check(where+" before any load", "host term", goTerm(), libTerm(row))
				for i, ld := range loads {
					termBefore := goTerm()
					w := h.request("s")
					h.healthy("s")
					g := h.granted(w)
					ch := h.child("s")
					ll := llama.NewLoadLog()
					warnsBefore := r5Warns(h)
					for _, line := range append(append([]string{}, ld.before...), ld.after...) {
						ll.Feed(line)
						ch.mu.Lock()
						ch.load = ll.Snapshot()
						ch.mu.Unlock()
						h.step(evTick{})
					}
					goWarns := r5Warns(h) - warnsBefore
					var ready map[string]any
					lib.call(t, &ready, "load_log_reduce", append([]string{}, ld.before...))
					ready["v"] = 1 // as load_log_on_ready stores it: the format the library reads back
					prior := map[string]any{"reduced": ready, "reduced_end": row["reduced_end"]}
					if prior["reduced_end"] == nil {
						prior["reduced_end"] = map[string]any{}
					}
					var end map[string]any
					lib.call(t, &end, "load_log_on_end", append([]string{}, ld.after...), nil, map[string]any{"prior": prior, "args": args, "lines_dropped": 0})
					libWarns := 0
					if ws, ok := end["warnings"].([]any); ok {
						libWarns = len(ws)
					}
					at := fmt.Sprintf("%s, load %d", where, i+1)
					check(at, "drift warnings", goWarns, libWarns)
					if goWarns > 0 {
						warned++
					}
					row["reduced_end"] = end
					h.release(g)
					h.unloadNow("s")
					h.advance(time.Minute)
					h.viewChanged()
					check(at+" after it", "host term", goTerm(), libTerm(row))
					if goTerm() > termBefore {
						rose++
					}
				}
			}
		}
	}
	t.Logf("%d comparisons, %d differences; Go warned in %d loads, its term rose after %d", d.n, len(d.diffs), warned, rose)
	if d.n < 500 || warned < 10 || rose < 4 {
		t.Fatalf("%d comparisons: the inputs shrank", d.n)
	}
	for _, s := range d.diffs {
		t.Error(s)
	}
}

// r5Warns counts the WARN learnedNeed events (the drift warnings).
func r5Warns(h *harness) int {
	n := 0
	for _, e := range h.histTypes(history.TLearnedNeed) {
		if e.Severity == history.Warn {
			n++
		}
	}
	return n
}
