//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ggufgen"
)

// The llama package's gguf-facts tool (examples/engines/llama/tools/gguf-facts) runs in the
// probe sandbox as a script's probe runs it, reads the model through its
// {file:} token, and answers the figures the scheduler's own reader (ConfigNeeds) gave
// for the same file.
func TestProbe_GGUFFactsInTheSandbox(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gguf-facts")
	if out, err := exec.Command("go", "build", "-o", bin, "../../examples/engines/llama/tools/gguf-facts").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	tool, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	_, ph := probeStore(t, map[string][]byte{"gguf-facts": tool}, nil)
	path, _ := ph.deps.FilePath("w.bin")
	if err := ggufgen.Write(path, ggufgen.Qwen35_4B()); err != nil {
		t.Fatal(err)
	}
	out, err := ph.probeWith(context.Background(), "toy", "p1", "gguf-facts", []string{"--model", "{file:w.bin}", "--kv-quant", "q8_0", "--ctx-per-slot", "8192"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Schema           string `json:"schema"`
		FileBytes        int64  `json:"file_bytes"`
		DequantCellBytes int    `json:"dequant_cell_bytes"`
		Checkpoint       struct {
			Family    string `json:"family"`
			CellBytes int64  `json:"cell_bytes"`
		} `json:"checkpoint"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	st, _ := os.Stat(path)
	if got.Schema != "potluck-gguf-facts/1" || got.FileBytes != st.Size() || got.DequantCellBytes != 4096 ||
		got.Checkpoint.Family != "recurrent" || got.Checkpoint.CellBytes != 52690944 {
		t.Fatalf("tool %+v, file %d bytes", got, st.Size())
	}
	// a file it refuses: the error a script gets, and can carry to the API,
	// names no folder of this machine
	if err := os.WriteFile(path, []byte("not a model"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ph.probeWith(context.Background(), "toy", "p1", "gguf-facts", []string{"--model", "{file:w.bin}"}, 0)
	if err == nil || !strings.Contains(err.Error(), "gguf: w.bin: bad magic") || strings.Contains(err.Error(), filepath.Dir(path)) {
		t.Fatalf("error %v", err)
	}
}
