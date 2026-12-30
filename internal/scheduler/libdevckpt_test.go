package scheduler

import (
	"testing"

	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// The llama library's device checkpoint copies against devckpt.go (R7.5,
// first piece): dev_ckpt_copies over profiles' extra_args, parallel slots
// and the setting. (The shares are the probe helpers' ckpt_shares, which
// has its own differential on that branch.)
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
				v, err := llamalib.CallStar(th, g, "dev_ckpt_copies", starlark.Tuple{prof, cl})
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
	t.Logf("%d compared", compared)
}
