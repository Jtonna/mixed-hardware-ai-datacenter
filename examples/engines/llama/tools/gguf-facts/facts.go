package main

import "github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"

// Facts about a model file that only this tool reports, read from the header
// and the tensor list. The scheduler does not read them.

// DequantCellBytes is the f16 bytes per KV cell of the largest attention
// layer of m (n_embd_k_gqa + n_embd_v_gqa, times 2): an RPC worker's
// flash-attention dequant buffer per cell.
func DequantCellBytes(m *gguf.Meta) (int, error) {
	best := 0
	for il := 0; il < m.TrunkLayers(); il++ {
		if !m.HasKV(il) {
			continue
		}
		k, err := m.NEmbdKGqa(il)
		if err != nil {
			return 0, err
		}
		v, err := m.NEmbdVGqa(il)
		if err != nil {
			return 0, err
		}
		best = max(best, (k+v)*2)
	}
	return best, nil
}

// LazyInputMiB is what the llama fork reads on demand of the model at path
// (LazyInputBytes), in MiB rounded down, over every shard.
func LazyInputMiB(path string) (int, error) {
	var bytes int64
	for _, f := range gguf.ShardPaths(path) {
		ts, err := gguf.ReadTensors(f)
		if err != nil {
			return 0, err
		}
		bytes += LazyInputBytes(ts)
	}
	return int(bytes >> 20), nil
}

// LazyReadMinBytes is the size above which the llama fork reads a tensor
// that a model marks for it on demand from the mapped file instead of
// loading it (llama-model-loader.cpp lazy_read::add, --lazy-mode auto).
const LazyReadMinBytes = 4 << 30

// LazyInputBytes is the part of the input layer the llama fork reads on
// demand (its default --lazy-mode auto, with the file mapped): the
// per-layer token table (per_layer_token_embd.weight, the one tensor the
// fork's models mark for it) when it is over LazyReadMinBytes. Such a tensor
// is mapped, not held; only the rows read stay resident.
func LazyInputBytes(ts []gguf.Tensor) int64 {
	var n int64
	for _, t := range ts {
		if t.Name == "per_layer_token_embd.weight" && t.Bytes > LazyReadMinBytes {
			n += t.Bytes
		}
	}
	return n
}
