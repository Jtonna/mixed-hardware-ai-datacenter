package scheduler

import (
	"math/rand"
	"testing"

	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/needstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// figDict is a projection line as the library reads it.
func figDict(f needstore.ProjectionFigures) *starlark.Dict {
	d := starDict(map[string]any{"model_mib": f.ModelMiB, "context_mib": f.ContextMiB, "compute_mib": f.ComputeMiB,
		"output_mib": f.OutputMiB, "self_mib": f.SelfMiB, "resident_mib": f.ResidentMiB, "lazy_mib": f.LazyMiB, "scratch_mib": f.ScratchMiB})
	var draft starlark.Value = starlark.None
	if f.Draft != nil {
		draft = starDict(map[string]any{"scratch_mib": f.Draft.ScratchMiB})
	}
	_ = d.SetKey(starlark.String("draft"), draft)
	return d
}

// The llama library's host charge against lazyinput.go (R7.5, second
// piece): lazy_reads over load-mode argument sets, and
// projected_host_mib_on over random projection rows, settings, lazily read
// sizes and shared or discrete hosts.
func TestLibraryHostChargeMatchesGo(t *testing.T) {
	g, th := llamaLib(t)
	argsets := [][]string{nil, {"--no-mmap"}, {"-lm", "none"}, {"-lm", "dio"}, {"-lm", "mmap"}, {"--load-mode=dio"}, {"--load-mode"},
		{"-lzm", "off"}, {"--lazy-mode=off"}, {"--lazy-mode", "on"}, {"-c", "4096", "-lzm"}, {"--no-mmap=1"}, {"-lm=none", "x"}}
	rng := rand.New(rand.NewSource(11))
	compared := 0
	for range 4000 {
		args := argsets[rng.Intn(len(argsets))]
		noMmap := rng.Intn(4) == 0
		resident := []int{-5, 0, 512, 1024, 20000}[rng.Intn(5)]
		lazyIn := []int{-1, 0, 500, 10987, 30000}[rng.Intn(5)]
		shared := rng.Intn(2) == 0
		f := needstore.ProjectionFigures{ModelMiB: rng.Intn(20000), ContextMiB: rng.Intn(3000), ComputeMiB: rng.Intn(800),
			OutputMiB: rng.Intn(3), ResidentMiB: rng.Intn(500), LazyMiB: rng.Intn(15000) - 100, ScratchMiB: rng.Intn(64)}
		if rng.Intn(2) == 0 {
			f.SelfMiB = rng.Intn(600)
		}
		if rng.Intn(3) == 0 {
			f.Draft = &needstore.ProjectionDraft{ScratchMiB: rng.Intn(40)}
		}
		doc := needstore.ProjectionDoc{Host: f, LazySplit: rng.Intn(2) == 0}

		h := newHarness(t)
		h.c.needs = &lazySizer{NeedProvider: h.c.needs, mib: lazyIn}
		h.cfg.Defaults.HostNoMmap, h.cfg.Defaults.HostLazyResidentMiB = noMmap, resident
		p := &core.Profile{Name: "q", Kind: core.KindLlama, Model: "q.gguf", ExtraArgs: args}
		want := h.c.projectedHostMiBOn(p, doc, shared)

		prof := starDict(map[string]any{"extra_args": append([]string{}, args...)})
		cl := starDict(map[string]any{"host_no_mmap": noMmap, "host_lazy_resident_mib": resident})
		sd := starlark.NewDict(2)
		_ = sd.SetKey(starlark.String("host"), figDict(f))
		_ = sd.SetKey(starlark.String("lazy_split"), starlark.Bool(doc.LazySplit))
		v, err := llamalib.CallStar(th, g, "projected_host_mib_on", starlark.Tuple{prof, cl, sd, starlark.Bool(shared), starlark.MakeInt(lazyIn)})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := starlark.AsInt32(v); got != want {
			t.Errorf("args %v no_mmap %v resident %d lazy %d shared %v doc %+v: library %d, go %d", args, noMmap, resident, lazyIn, shared, doc, got, want)
		}
		r, err := llamalib.CallStar(th, g, "lazy_reads", starlark.Tuple{prof, starlark.Bool(noMmap)})
		if err != nil {
			t.Fatal(err)
		}
		if bool(r.(starlark.Bool)) != lazyReads(p, noMmap) {
			t.Errorf("lazy_reads %v %v: library %v, go %v", args, noMmap, r, lazyReads(p, noMmap))
		}
		compared++
	}
	t.Logf("%d compared", compared)
}
