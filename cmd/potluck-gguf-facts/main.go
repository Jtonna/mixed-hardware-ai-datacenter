// Command potluck-gguf-facts is the llama engine package's facts tool
// (tools/<platform>/gguf-facts): it reads a GGUF model's header and tensor
// list, never its tensor data, and prints the memory facts the scheduler's
// Go path reads from them, as one JSON object (schema potluck-gguf-facts/1),
// for a profile script's probe():
//
//	gguf-facts --model {file:<rel>} [--kv-quant q8_0] [--ctx-per-slot 8192]
//
// The figures come from the same code the Go path uses (scheduler
// ConfigNeeds: DequantCellBytes, CheckpointOf, LazyInputMiB), so a script
// that charges with them charges what the Go path would. It runs in the
// probe sandbox: header reads take a few MiB.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Schema is the output's schema string.
const Schema = "potluck-gguf-facts/1"

// Facts is the output.
type Facts struct {
	Schema    string `json:"schema"`
	FileBytes int64  `json:"file_bytes"` // every shard
	Shards    int    `json:"shards"`
	// DequantCellBytes: f16 bytes per KV cell of the largest attention
	// layer (an RPC worker's flash-attention dequant buffer per cell).
	DequantCellBytes int        `json:"dequant_cell_bytes"`
	Checkpoint       Checkpoint `json:"checkpoint"`
	// LazyInputMiB: what the llama fork reads on demand, MiB rounded down.
	LazyInputMiB int `json:"lazy_input_mib"`
}

// Checkpoint is one context checkpoint of the profile's settings.
type Checkpoint struct {
	Family    string `json:"family"`
	CellBytes int64  `json:"cell_bytes"`
	Estimate  bool   `json:"estimate"`
	Unknown   bool   `json:"unknown"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "gguf-facts:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("gguf-facts", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	model := fs.String("model", "", "the model file (the first shard of a split model)")
	kv := fs.String("kv-quant", "", "the KV cache type (default f16)")
	ctx := fs.Int("ctx-per-slot", 0, "the context per slot, in tokens")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *model == "" || fs.NArg() != 0 {
		return errors.New("usage: gguf-facts --model PATH [--kv-quant Q] [--ctx-per-slot N]")
	}
	f, err := Read(*model, *kv, *ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(f)
}

// Read is the facts of the model at path for a profile with kvQuant and
// ctxPerSlot.
func Read(path, kvQuant string, ctxPerSlot int) (Facts, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Facts{}, err
	}
	f := Facts{Schema: Schema}
	for _, s := range gguf.ShardPaths(abs) {
		st, err := os.Stat(s)
		if err != nil {
			return Facts{}, err
		}
		f.FileBytes += st.Size()
		f.Shards++
	}
	needs := &scheduler.ConfigNeeds{Cfg: &config.Config{ModelsDir: filepath.Dir(abs)}}
	p := &core.Profile{Kind: core.KindLlama, Model: filepath.Base(abs), KVQuant: kvQuant, Ctx: ctxPerSlot}
	if f.DequantCellBytes, err = needs.DequantCellBytes(p); err != nil {
		return Facts{}, err
	}
	ck, err := needs.CheckpointOf(p)
	if err != nil {
		return Facts{}, err
	}
	f.Checkpoint = Checkpoint{Family: string(ck.Family), CellBytes: ck.CellBytes, Estimate: ck.Estimate, Unknown: ck.Unknown}
	if f.LazyInputMiB, err = needs.LazyInputMiB(p); err != nil {
		return Facts{}, err
	}
	return f, nil
}
