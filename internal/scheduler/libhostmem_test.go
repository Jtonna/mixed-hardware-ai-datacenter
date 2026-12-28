package scheduler

import (
	"math/rand"
	"testing"

	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
)

// The llama library's host memory term against hostMemoryOf (R7.5, third
// piece): random profiles (their own --ctx-checkpoints and --cache-ram in
// every accepted and refused spelling, slots, host setting), settings and
// checkpoint cells; the run's log memory (a checkpoint size learned from
// a load) is run-time state the library does not hold.
func TestLibraryHostMemoryTermMatchesGo(t *testing.T) {
	g, th := llamaLib(t)
	argsets := [][]string{nil, {"--ctx-checkpoints", "3"}, {"--ctx-checkpoints=5"}, {"-ctxcp", "2"}, {"--ctx-checkpoints", "x"},
		{"--cache-ram", "2048"}, {"--cache-ram=0"}, {"-cram", "-1"}, {"--cache-ram", "512", "--ctx-checkpoints", "0"},
		{"--ctx-checkpoints"}, {"-c", "4096"}}
	cells := []int64{0, 1, 320 << 20, 6<<20 + 123, 1 << 30}
	rng := rand.New(rand.NewSource(13))
	compared := 0
	for range 3000 {
		args := argsets[rng.Intn(len(argsets))]
		host := []string{"", core.HostServer, core.HostNode, "auto"}[rng.Intn(4)]
		par := rng.Intn(5)
		cell := cells[rng.Intn(len(cells))]
		h := newHarness(t)
		d := &h.cfg.Defaults
		d.CtxCheckpoints, d.CacheRAMMiB, d.NodeHostCacheRAMMiB = rng.Intn(40)-2, rng.Intn(9000)-100, rng.Intn(5000)
		d.CountHostMemory = rng.Intn(2) == 0
		p := &core.Profile{Name: "q", Kind: core.KindLlama, Model: "q.gguf", Parallel: par, Host: host, ExtraArgs: args}
		h.c.needs = modelCkpts{NeedProvider: h.c.needs, by: map[string]estimate.Ckpt{"q": {Family: gguf.FamilyRecurrent, CellBytes: cell}}}
		want, ok := h.c.hostMemoryOf(p, host == core.HostNode)
		if !ok {
			t.Fatalf("no host memory for %+v", p)
		}
		prof := starDict(map[string]any{"extra_args": append([]string{}, args...), "parallel": par, "host": string(host)})
		cl := starDict(map[string]any{"ctx_checkpoints": d.CtxCheckpoints, "cache_ram_mib": d.CacheRAMMiB,
			"node_host_cache_ram_mib": d.NodeHostCacheRAMMiB, "count_host_memory": d.CountHostMemory})
		v, err := starlark.Call(th, g["host_memory_term"], starlark.Tuple{prof, cl, starlark.MakeInt64(cell)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := v.(*starlark.Dict)
		get := func(k string) int {
			x, _, _ := r.Get(starlark.String(k))
			n, _ := starlark.AsInt32(x)
			return n
		}
		counted, _, _ := r.Get(starlark.String("counted"))
		if get("checkpoints") != want.Checkpoints || get("checkpoints_mib") != want.CheckpointsMiB || get("prompt_cache_mib") != want.PromptCacheMiB ||
			bool(counted.(starlark.Bool)) != want.Counted || get("term_mib") != want.TermMiB() {
			t.Errorf("args %v host %q parallel %d cell %d settings %d/%d/%d/%v: library %v, go %d %d %d %v %d", args, host, par, cell,
				d.CtxCheckpoints, d.CacheRAMMiB, d.NodeHostCacheRAMMiB, d.CountHostMemory, r,
				want.Checkpoints, want.CheckpointsMiB, want.PromptCacheMiB, want.Counted, want.TermMiB())
		}
		compared++
	}
	t.Logf("%d compared", compared)
}
