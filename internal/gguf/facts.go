package gguf

// Facts a llama load's memory needs beside the tool's projection, read from
// a model's header and tensor list. The scheduler (ConfigNeeds, which keeps
// them per file version) and the llama package's facts tool both read them
// here.

// DequantCellBytes is the f16 bytes per KV cell of the largest attention
// layer of m (n_embd_k_gqa + n_embd_v_gqa, times 2): an RPC worker's
// flash-attention dequant buffer per cell.
func DequantCellBytes(m *Meta) (int, error) {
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
	for _, f := range ShardPaths(path) {
		ts, err := ReadTensors(f)
		if err != nil {
			return 0, err
		}
		bytes += LazyInputBytes(ts)
	}
	return int(bytes >> 20), nil
}
