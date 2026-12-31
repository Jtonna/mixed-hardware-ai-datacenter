package gguf_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ggufgen"
)

// The tensor list is read from the infos, sizes from the data offsets.
func TestReadTensors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.gguf")
	spec := ggufgen.Spec{Tensors: []ggufgen.Tensor{
		{Name: "token_embd.weight", Bytes: 1000},
		{Name: "blk.0.attn_q.weight", Bytes: 64},
		{Name: "per_layer_token_embd.weight", Bytes: 5000},
		{Name: "output_norm.weight", Bytes: 32},
		{Name: "output.weight", Bytes: 900},
	}}
	if err := ggufgen.Write(path, spec); err != nil {
		t.Fatal(err)
	}
	ts, err := gguf.ReadTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 5 {
		t.Fatalf("%+v", ts)
	}
	// 32-byte aligned: 1000 -> 1024, 5000 -> 5024; the last one to the end of the file (900 and its padding)
	got := map[string]int64{}
	for _, x := range ts {
		got[x.Name] = x.Bytes
	}
	if got["token_embd.weight"] != 1024 || got["blk.0.attn_q.weight"] != 64 || got["per_layer_token_embd.weight"] != 5024 || got["output.weight"] != 928 {
		t.Fatalf("%v", got)
	}
	// metadata reading is unchanged by the tensors
	if m, err := gguf.ReadMeta(path); err != nil || m.TensorCount != 5 {
		t.Fatal(m, err)
	}
	// a truncated file is an error, not a panic
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(path, b[:len(b)/3], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gguf.ReadTensors(path); err == nil {
		t.Fatal("truncated: want an error")
	}
}

// Every shard of a split model is read; one that cannot be read is an error,
// never an empty list.
func TestReadTensorsSplitShards(t *testing.T) {
	dir := t.TempDir()
	p1, p2 := filepath.Join(dir, "X-00001-of-00002.gguf"), filepath.Join(dir, "X-00002-of-00002.gguf")
	if err := ggufgen.Write(p1, ggufgen.Spec{Tensors: []ggufgen.Tensor{
		{Name: "token_embd.weight", Bytes: 1000},
		{Name: "blk.0.attn_q.weight", Bytes: 64},
		{Name: "output_norm.weight", Bytes: 32},
		{Name: "output.weight", Bytes: 900}}}); err != nil {
		t.Fatal(err)
	}
	if err := ggufgen.Write(p2, ggufgen.Spec{Tensors: []ggufgen.Tensor{
		{Name: "per_layer_token_embd.weight", Bytes: 5000},
		{Name: "blk.1.attn_q.weight", Bytes: 64}}}); err != nil {
		t.Fatal(err)
	}
	for i, f := range gguf.ShardPaths(p1) {
		if ts, err := gguf.ReadTensors(f); err != nil || len(ts) != 4-2*i {
			t.Fatalf("shard %d: %+v %v", i+1, ts, err)
		}
	}
	b, err := os.ReadFile(p2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, b[:len(b)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if ts, err := gguf.ReadTensors(p2); err == nil {
		t.Fatalf("a cut shard: %+v, want an error", ts)
	}
	os.Remove(p2)
	if _, err := gguf.ReadTensors(p2); err == nil {
		t.Fatal("missing shard: want an error")
	}
}

// A shard with zero tensors (a header only) reads as an empty list: no
// error.
func TestReadTensorsZeroTensorShard(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "X-00002-of-00002.gguf")
	if err := ggufgen.Write(p, ggufgen.Spec{}); err != nil {
		t.Fatal(err)
	}
	ts, err := gguf.ReadTensors(p)
	if err != nil || len(ts) != 0 {
		t.Fatalf("%+v %v", ts, err)
	}
}

func TestShardPaths(t *testing.T) {
	d := filepath.Join("models", "q")
	got := gguf.ShardPaths(filepath.Join(d, "Qwen4-35B-00001-of-00002.gguf"))
	want := []string{filepath.Join(d, "Qwen4-35B-00001-of-00002.gguf"), filepath.Join(d, "Qwen4-35B-00002-of-00002.gguf")}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if got := gguf.ShardPaths("m.gguf"); !slices.Equal(got, []string{"m.gguf"}) {
		t.Fatal(got)
	}
}

// The tensor dimensions are read.
func TestReadTensorsDims(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gguf")
	spec := ggufgen.Spec{Tensors: []ggufgen.Tensor{
		{Name: "token_embd.weight", Bytes: 1000, Dims: []uint64{64, 1000}},
		{Name: "blk.0.attn_q.weight", Bytes: 64},
		{Name: "output.weight", Bytes: 500, Dims: []uint64{64, 900}},
	}}
	if err := ggufgen.Write(path, spec); err != nil {
		t.Fatal(err)
	}
	ts, err := gguf.ReadTensors(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.Name == "blk.0.attn_q.weight" && (len(x.Dims) != 1 || x.Dims[0] != 64 || x.Bytes < 64) {
			t.Fatalf("%+v", x)
		}
	}
}
