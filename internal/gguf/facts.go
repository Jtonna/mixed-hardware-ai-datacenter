package gguf

// Facts about a model file that the facts tool (cmd/potluck-gguf-facts)
// reports, read from the header and the tensor list. The scheduler does not
// read them.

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
