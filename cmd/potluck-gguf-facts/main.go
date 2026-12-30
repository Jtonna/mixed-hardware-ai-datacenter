// Command potluck-gguf-facts is the llama engine package's facts tool
// (tools/<platform>/gguf-facts): it reads a GGUF model's header and tensor
// list, never its tensor data, and prints the memory facts the scheduler's
// Go path reads from them, as one JSON object (schema potluck-gguf-facts/1),
// for a profile script's probe():
//
//	gguf-facts --model {file:<rel>} [--kv-quant q8_0] [--ctx-per-slot 8192]
//
// The figures come from the same code the Go path uses (gguf
// DequantCellBytes and LazyInputMiB, estimate Checkpoint; the scheduler's
// ConfigNeeds only keeps them per file version), so a script that charges
// with them charges what the Go path would. It runs in the probe sandbox:
// header reads take a few MiB.
//
// Its input is bounded before the figures are read: maxHeaderBytes over the
// headers of all shards, maxTensors per file, regular files only. It reads
// the named model and its shards, nothing else: a shard that links out of
// the model's folder is refused. Its errors, which a script's failure can
// carry to the scheduler's API, name files without their folder.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/estimate"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelpath"
)

// Schema is the output's schema string.
const Schema = "potluck-gguf-facts/1"

const (
	// maxHeaderBytes is over the headers and tensor lists of all shards
	// (real ones take up to some tens of MiB, most of it the tokenizer).
	maxHeaderBytes = 128 << 20
	// maxTensors is per file; real models list some thousands.
	maxTensors = 1 << 17
)

// Facts is the output.
type Facts struct {
	Schema    string `json:"schema"`
	FileBytes int64  `json:"file_bytes"` // every shard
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
	if *ctx < 0 {
		return errors.New("--ctx-per-slot is negative")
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
		return Facts{}, errors.New("the model's path cannot be resolved")
	}
	f, err := read(abs, kvQuant, ctxPerSlot, maxHeaderBytes)
	if err != nil {
		// the shared readers name the file with its folder
		dir := strings.TrimRight(filepath.Dir(abs), string(filepath.Separator)) + string(filepath.Separator)
		return Facts{}, errors.New(strings.ReplaceAll(err.Error(), dir, ""))
	}
	return f, nil
}

// checkFiles is the size of the model at abs, every shard, after its files
// are checked: in the model's folder, regular, headers within budget bytes.
func checkFiles(abs string, budget int64) (int64, error) {
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return 0, fmt.Errorf("%s: cannot be read", filepath.Base(abs))
	}
	var size int64
	for _, s := range gguf.ShardPaths(abs) {
		// a model folder of links (a download cache) keeps its files in one
		// other folder: the model's own, once resolved
		r, err := filepath.EvalSymlinks(s)
		if err != nil {
			return 0, fmt.Errorf("%s: cannot be read", filepath.Base(s))
		}
		if d := filepath.Dir(r); d != filepath.Dir(abs) && d != filepath.Dir(real) {
			return 0, fmt.Errorf("%s: links out of the model's folder", filepath.Base(s))
		}
		n, err := gguf.CheckHeader(s, budget, maxTensors)
		if err != nil {
			return 0, err
		}
		budget -= n
		st, err := os.Stat(s)
		if err != nil {
			return 0, fmt.Errorf("%s: cannot be read", filepath.Base(s))
		}
		size += st.Size()
	}
	return size, nil
}

func read(abs, kvQuant string, ctxPerSlot int, budget int64) (Facts, error) {
	f := Facts{Schema: Schema}
	var err error
	if f.FileBytes, err = checkFiles(abs, budget); err != nil {
		return Facts{}, err
	}
	// the rule every profile's model path follows
	path, err := modelpath.Join(filepath.Dir(abs), filepath.Base(abs))
	if err != nil {
		return Facts{}, err
	}
	m, err := gguf.ReadMeta(path)
	if err != nil {
		return Facts{}, err
	}
	if f.DequantCellBytes, err = gguf.DequantCellBytes(m); err != nil {
		return Facts{}, err
	}
	if kvQuant == "" {
		kvQuant = "f16"
	}
	ck := estimate.Checkpoint(m, kvQuant, ctxPerSlot)
	f.Checkpoint = Checkpoint{Family: string(ck.Family), CellBytes: ck.CellBytes, Estimate: ck.Estimate, Unknown: ck.Unknown}
	if f.LazyInputMiB, err = gguf.LazyInputMiB(path); err != nil {
		return Facts{}, err
	}
	return f, nil
}
