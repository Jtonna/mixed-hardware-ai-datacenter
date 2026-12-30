package scheduler

import (
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// Go's planner inputs as the llama library takes them.

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func profM(p core.Profile) llamalib.M {
	return llamalib.M{"kind": string(p.Kind), "model": p.Model, "ctx": p.Ctx, "parallel": p.Parallel, "kv_quant": p.KVQuant,
		"flash_attn": p.FlashAttn, "extra_args": nonNil(p.ExtraArgs), "tensor_split": nonNil(p.TensorSplit), "host_device_first": p.HostDeviceFirst}
}

func clM(o engine.BuildOptions, noMmap bool) llamalib.M {
	return llamalib.M{"server_bin": o.ServerBin, "models_dir": o.ModelsDir, "local_device": o.LocalDevice, "cache_ram_mib": o.CacheRAMMiB,
		"ctx_checkpoints": o.CtxCheckpoints, "checkpoint_near_min_step": o.Checkpoints.NearMinStep, "ctx_checkpoints_device": o.Checkpoints.Device,
		"host_device_first": o.HostDeviceFirst, "host_no_mmap": noMmap}
}

func placementM(pl core.Placement) llamalib.M {
	nodes := make([]any, len(pl.Nodes))
	for i, n := range pl.Nodes {
		nodes[i] = llamalib.M{"id": string(n.ID), "addr": n.Addr, "local": n.Local, "budget_mib": n.BudgetMiB, "split_mib": n.SplitMiB}
	}
	return llamalib.M{"nodes": nodes, "tensor_split": nonNil(pl.TensorSplit), "host": string(pl.Host),
		"host_device_first": pl.HostDeviceFirst, "host_reserve_mib": pl.HostReserveMiB}
}
