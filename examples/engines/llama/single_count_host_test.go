package llama_test

import (
	"context"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Review S3 (second round): a twin made while host memory was not counted
// (the twin tool refuses one Go counts, and always writes ckpt_*) reads
// count_host_memory when it plans, from engine_settings.llama
// (cluster_settings): turned on after the twin was made, the next plan
// adds the term Go adds (ctx_checkpoints 32 x 2 slots x 50.25 MiB, rounded
// up, and node_host_cache_ram_mib 512); turned off again, it is gone; on
// from the start, the same. The other order, the setting on before the
// twin is made, is refused by twin make (TestMakeRefusals, "host memory
// counted").
func TestTwinReadsCountHostMemoryWhenItPlans(t *testing.T) {
	_, _, facts, _ := singleFleet()
	p := core.Profile{Model: "w.gguf", Ctx: 8192, Parallel: 2}
	opts := singleOptions(p, 2000)
	opts["ckpt_family"], opts["ckpt_cell_mib"], opts["ckpt_unknown"] = "recurrent", "50.25", "false"
	src := singleScript(t, nil)
	need := func(count bool) int64 {
		es := map[string]map[string]any{"llama": {"count_host_memory": count, "node_host_cache_ram_mib": int64(512)}}
		pl, err := script.Run(context.Background(), src, script.Request{Profile: "twin", Options: opts, EngineSettings: es},
			&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		return pl.Roles[0].Needs.DeviceMiB
	}
	const term = 3216 + 512
	for i, c := range []struct {
		count bool
		want  int64
	}{{false, 2000}, {true, 2000 + term}, {false, 2000}, {true, 2000 + term}, {true, 2000 + term}} {
		if got := need(c.count); got != c.want {
			t.Fatalf("plan %d, count_host_memory %v: need %d, want %d", i+1, c.count, got, c.want)
		}
	}
}
