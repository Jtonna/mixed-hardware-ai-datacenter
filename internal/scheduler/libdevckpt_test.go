package scheduler

import (
	"math/rand"
	"reflect"
	"testing"

	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// The llama library's device checkpoint terms against devckpt.go (R7.5,
// first piece): dev_ckpt_copies over profiles' extra_args, parallel slots
// and the setting; dev_ckpt_shares over random totals and device lines.
func TestLibraryDevCheckpointsMatchGo(t *testing.T) {
	g, th := llamaLib(t)
	argsets := [][]string{nil, {"--ctx-checkpoints-device", "3"}, {"--ctx-checkpoints-device", "x"}, {"--ctx-checkpoints-device"},
		{"--ctx-checkpoints-device", "2", "-c", "4", "--ctx-checkpoints-device", "5"}, {"--ctx-checkpoints-device", "5", "--ctx-checkpoints-device", "y"},
		{"--ctx-checkpoints-device", "+2"}, {"--ctx-checkpoints-device", "-1"}, {"--ctx-checkpoints-device", "0"}, {"--ctx-checkpoints", "7"}}
	compared := 0
	for _, setting := range []int{-1, 0, 1, 8} {
		h := newHarness(t)
		h.cfg.Defaults.CtxCheckpointsDevice = setting
		for _, args := range argsets {
			for _, par := range []int{0, 1, 4} {
				p := &core.Profile{Name: "p", Kind: core.KindLlama, Model: "m.gguf", Parallel: par, ExtraArgs: args}
				prof := starDict(map[string]any{"extra_args": append([]string{}, args...), "parallel": par})
				cl := starDict(map[string]any{"ctx_checkpoints_device": setting})
				v, err := starlark.Call(th, g["dev_ckpt_copies"], starlark.Tuple{prof, cl}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if lib, _ := starlark.AsInt32(v); lib != h.c.devCkptCopies(p) {
					t.Errorf("setting %d args %v parallel %d: library %d, go %d", setting, args, par, lib, h.c.devCkptCopies(p))
				}
				compared++
			}
		}
	}
	rng := rand.New(rand.NewSource(7))
	for i := range 2000 {
		models := make([]int, rng.Intn(7))
		vals := make([]starlark.Value, len(models))
		for j := range models {
			models[j] = rng.Intn(20000) - 2000*(i%3) // some negative and zero lines
			vals[j] = starlark.MakeInt(models[j])
		}
		total := rng.Float64() * 5000
		if i%10 == 0 {
			total = float64(rng.Intn(4000))
		}
		v, err := starlark.Call(th, g["dev_ckpt_shares"], starlark.Tuple{starlark.Float(total), starlark.NewList(vals)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var lib []int
		l := v.(*starlark.List)
		for j := range l.Len() {
			n, _ := starlark.AsInt32(l.Index(j))
			lib = append(lib, n)
		}
		if want := devCkptShares(total, models); !reflect.DeepEqual(lib, want) && !(len(lib) == 0 && len(want) == 0) {
			t.Errorf("total %v models %v: library %v, go %v", total, models, lib, want)
		}
		compared++
	}
	t.Logf("%d compared", compared)
}
