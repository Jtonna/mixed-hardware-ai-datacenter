package llama_test

import (
	"encoding/json"
	"math"
	"math/rand"
	"strconv"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"go.starlark.net/starlark"
)

// TestCheckpointRoundingMatchesGo: the library's host_memory_term rounds n
// checkpoints up to whole MiB as the scheduler does, for every input:
//
//   - a known size: Go counts integer bytes (estimate.Ckpt.TotalMiB, n x
//     CellBytes rounded up to a MiB, internal/estimate/checkpoint.go); the
//     twin is given cell_mib as the plan check shows it (CellMiB(), JSON);
//   - a size read from the log: Go rounds the float, ceil(n x seen - 1e-9)
//     (hostMemoryOf, internal/scheduler/hostmem.go).
//
// The cases take exact multiples of a MiB, one byte below and above, and
// random sizes from one byte to 2^40 bytes, with n up to 65536
// checkpoints, products past 2^53 included.
func TestCheckpointRoundingMatchesGo(t *testing.T) {
	g, th := loadLib(t)
	const mib = 1 << 20
	prof := kv{}.with("extra_args", []string{}).with("parallel", 1)
	cl := func(n int) kv {
		return kv{}.with("ctx_checkpoints", n).with("count_host_memory", true).
			with("cache_ram_mib", 0).with("node_host_cache_ram_mib", 0)
	}
	var cells []int64
	for _, k := range []int64{1, 2, 3, 7, 50, 129, 1000, 4096, 65536, 1 << 20} {
		cells = append(cells, k*mib-1, k*mib, k*mib+1)
	}
	for _, b := range []int64{1, 2, 1023, 1024, 4097, 524288, 524289} {
		cells = append(cells, b)
	}
	r := rand.New(rand.NewSource(5))
	for range 300 {
		cells = append(cells, 1+r.Int63n(1<<40))
	}
	ns := []int{1, 2, 3, 8, 32, 64, 1000, 1024, 4096, 65536}

	n, differ := 0, 0
	for _, cb := range cells {
		ck := estimate.Ckpt{CellBytes: cb}
		shown, _ := json.Marshal(ck.CellMiB()) // as the plan check shows it
		cell, err := strconv.ParseFloat(string(shown), 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range ns {
			want := ck.TotalMiB(k)
			ckD := kv{}.with("family", "plain").with("cell_mib", cell).with("unknown", false)
			got := ckptMiB(t, g, th, prof, cl(k), ckD, kv{})
			n++
			if toInt(got) != want {
				differ++
				if differ <= 10 {
					t.Errorf("known size %d bytes (cell_mib %s) x %d: library %v MiB, Go %d MiB", cb, shown, k, got, want)
				}
			}
		}
	}

	// a size read from the log: the log's MiB figure, as Go and the
	// reducer keep it (a float)
	var seens []float64
	for _, k := range []float64{1, 2, 50, 129, 4096} {
		seens = append(seens, k, math.Nextafter(k, 0), math.Nextafter(k, 2*k), k+0.001, k-0.001, k+0.5)
	}
	for range 200 {
		seens = append(seens, math.Round(r.Float64()*1e8)/1e3) // three decimals, as the log prints
	}
	for _, seen := range seens {
		for _, k := range ns {
			want := int(math.Ceil(float64(k)*seen - 1e-9))
			row := kv{}.with("reduced_end", kv{}.with("v", 1).with("host_mem", kv{}.with("largest_checkpoint_mib", seen)))
			ckD := kv{}.with("family", "windowed").with("cell_mib", 0.0).with("unknown", true)
			got := ckptMiB(t, g, th, prof, cl(k), ckD, row)
			n++
			if toInt(got) != want {
				differ++
				if differ <= 10 {
					t.Errorf("logged size %v MiB x %d: library %v MiB, Go %d MiB", seen, k, got, want)
				}
			}
		}
	}
	if n < 5000 {
		t.Fatalf("only %d comparisons", n)
	}
	t.Logf("%d comparisons, %d differences", n, differ)
}

// ckptMiB is host_memory_term(...)["checkpoints_mib"] on the host node.
func ckptMiB(t *testing.T, g starlark.StringDict, th *starlark.Thread, prof, cl, ck, row kv) any {
	t.Helper()
	v, err := callStarErr(g, th, "host_memory_term", prof, cl, ck, row, true)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := v.(*starlark.Dict).Get(starlark.String("checkpoints_mib"))
	if err != nil || got == nil {
		t.Fatalf("no checkpoints_mib in %v", v)
	}
	return fromStar(got)
}

func toInt(v any) int {
	if n, ok := v.(int64); ok {
		return int(n)
	}
	return -1
}
