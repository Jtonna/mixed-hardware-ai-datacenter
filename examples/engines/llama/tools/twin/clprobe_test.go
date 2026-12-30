package main

import (
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
)

// The release review's probe (wave 1 addendum): the CL table make writes
// into a twin, with the fill reserve on, keeps R5's two keys.
// Before the fix the table held the 7 pre-R5 keys only, so a twin made
// with fill_reserve_kib_per_token 8 never used the stored peaks.
func TestProbe_CLTableKeepsR5Keys(t *testing.T) {
	src, err := os.ReadFile("../../profiles/single.star")
	if err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"node_host_cache_ram_mib": 0.0, "ctx_checkpoints": 32.0, "checkpoint_near_min_step": 2048.0,
		"ctx_checkpoints_device": 2.0, "host_no_mmap": false, "worker_model_dir": true, "host_device_first": false,
		"fill_reserve_kib_per_token": 8.0, "count_host_memory": false, "cache_ram_mib": 0.0,
		"device_overhead_mib": 128.0, "host_overhead_mib": 1024.0}
	out, err := cltable.ForTwin(string(src), lib.Llama, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(out, "\nCL = {")
	j := strings.Index(out[i:], "\n}\n")
	t.Logf("CL table written:%s\n}", out[i:i+j])
	for _, k := range []string{`"fill_reserve_kib_per_token": 8,`, `"count_host_memory": False,`} {
		if !strings.Contains(out[i:i+j], k) {
			t.Errorf("the twin's CL table has no %s", k)
		}
	}
}
