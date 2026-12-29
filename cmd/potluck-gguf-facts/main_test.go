package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/ggufgen"
)

// leastCases is what the committed models give: the differential's floor.
const leastCases = 260

// The built tool, run as probe() runs it, against the Go path's own
// readers (a fresh ConfigNeeds per model, on the models folder the
// scheduler would use): every model ggufgen describes, plus variants, over
// a grid of KV types and contexts. 0 differences.
func TestFactsMatchConfigNeeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tool runs on Linux only in these tests")
	}
	bin := filepath.Join(t.TempDir(), "gguf-facts")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	models := map[string]ggufgen.Spec{
		"qwen35-4b.gguf":       ggufgen.Qwen35_4B(),
		"qwen38-27b.gguf":      ggufgen.Qwen38_27B(),
		"recurrent-27b.gguf":   ggufgen.RecurrentListed27B(),
		"gemma4-like.gguf":     ggufgen.Gemma4Like(),
		"gemma4-12b.gguf":      ggufgen.Gemma4_12B(),
		"plain.gguf":           {},
		"plain-wide.gguf":      {Blocks: 32, Embd: 4096, Heads: 32, HeadsKV: 8},
		"window.gguf":          {Blocks: 8, SlidingWindow: 256},
		"mtp.gguf":             {Blocks: 9, NextN: 1},
		"plain-tensors.gguf":   {Tensors: []ggufgen.Tensor{{Name: "token_embd.weight", Bytes: 4096}, {Name: "per_layer_token_embd.weight", Bytes: 9000}, {Name: "output.weight", Bytes: 2048}}},
		"hybrid-interval.gguf": {Arch: "qwen35", Blocks: 16, FullAttentionInterval: 4, SSMConv: 4, SSMInner: 1024, SSMState: 64, SSMGroups: 4},
	}
	for name, s := range models {
		if err := ggufgen.Write(filepath.Join(dir, name), s); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "garbage.gguf"), []byte("not a gguf"), 0o644)
	names := []string{"garbage.gguf", "missing.gguf"}
	for n := range models {
		names = append(names, n)
	}
	n, bad := 0, []string{}
	families, cells := map[string]bool{}, map[int64]bool{}
	for _, name := range names {
		for _, kv := range []string{"", "f16", "q8_0", "q4_0", "bf16"} {
			for _, ctx := range []int{0, 512, 8192, 131072} {
				n++
				where := fmt.Sprintf("%s kv=%q ctx=%d", name, kv, ctx)
				want, wantErr := goFacts(dir, name, kv, ctx)
				cmd := exec.Command(bin, "--model", filepath.Join(dir, name), "--kv-quant", kv, "--ctx-per-slot", strconv.Itoa(ctx))
				var out, errb bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &errb
				runErr := cmd.Run()
				switch {
				case wantErr != nil || runErr != nil:
					// both refuse; the tool names the file, never its folder
					if (wantErr == nil) != (runErr == nil) || out.Len() != 0 || !strings.Contains(errb.String(), name) || strings.Contains(errb.String(), dir) {
						bad = append(bad, fmt.Sprintf("%s: go error %v, tool %v %q", where, wantErr, runErr, errb.String()))
					}
					continue
				}
				var got Facts
				dec := json.NewDecoder(&out)
				dec.DisallowUnknownFields()
				if err := dec.Decode(&got); err != nil {
					bad = append(bad, fmt.Sprintf("%s: output %v", where, err))
					continue
				}
				families[got.Checkpoint.Family] = true
				cells[got.Checkpoint.CellBytes] = true
				if !reflect.DeepEqual(got, want) {
					bad = append(bad, fmt.Sprintf("%s: go %+v, tool %+v", where, want, got))
				}
			}
		}
	}
	t.Logf("%d cases, %d differences", n, len(bad))
	if len(bad) > 0 {
		t.Fatalf("the tool differs from the Go path:\n%s", strings.Join(bad, "\n"))
	}
	if len(families) < 3 || len(cells) < 10 {
		t.Fatalf("the models vary too little: families %v, %d checkpoint sizes", families, len(cells))
	}
	if n < leastCases {
		t.Fatalf("%d cases, want at least %d", n, leastCases)
	}
}

// goFacts is the Go path's figures for a profile of the model.
func goFacts(dir, name, kv string, ctx int) (Facts, error) {
	needs := &scheduler.ConfigNeeds{Cfg: &config.Config{ModelsDir: dir}}
	p := &core.Profile{Kind: core.KindLlama, Model: name, KVQuant: kv, Ctx: ctx}
	st, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		return Facts{}, err
	}
	f := Facts{Schema: Schema, FileBytes: st.Size()}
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

// Usage errors exit non-zero with nothing on stdout.
func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"--model"}, {"--model", "x", "extra"}, {"--nope"}} {
		var out bytes.Buffer
		if err := run(args, &out); err == nil || out.Len() != 0 {
			t.Errorf("%q: %v %q", args, err, out.String())
		}
	}
}

// The output has exactly the fields of the design; another one is an
// addition to the tool's contract.
func TestOutputFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.gguf")
	if err := ggufgen.Write(path, ggufgen.Spec{}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--model", path}, &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--model", path, "--ctx-per-slot", "-1"}, &out); err == nil {
		t.Error("a negative context was accepted")
	}
	keys := func(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }
	if k := keys(got); !slices.Equal(k, []string{"checkpoint", "dequant_cell_bytes", "file_bytes", "lazy_input_mib", "schema"}) {
		t.Errorf("fields %q", k)
	}
	if k := keys(got["checkpoint"].(map[string]any)); !slices.Equal(k, []string{"cell_bytes", "estimate", "family", "unknown"}) {
		t.Errorf("checkpoint fields %q", k)
	}
}

// header is a GGUF header with the given counts, then body.
func header(tensors, kvs uint64, body []byte) []byte {
	b := append([]byte("GGUF"), 3, 0, 0, 0)
	b = binary.LittleEndian.AppendUint64(b, tensors)
	b = binary.LittleEndian.AppendUint64(b, kvs)
	return append(b, body...)
}

func ggufStr(s string) []byte {
	return append(binary.LittleEndian.AppendUint64(nil, uint64(len(s))), s...)
}

// kvArr is one metadata entry: an array key of n elements of type et.
func kvArr(key string, et uint32, n uint64) []byte {
	b := binary.LittleEndian.AppendUint32(ggufStr(key), 9)
	b = binary.LittleEndian.AppendUint32(b, et)
	return binary.LittleEndian.AppendUint64(b, n)
}

// A file that lies about its lengths is refused with a short reason, no
// folder in it, and without reading the file to its end.
func TestInputIsBounded(t *testing.T) {
	arch := append(append(ggufStr("general.architecture"), 8, 0, 0, 0), ggufStr("llama")...)
	nested := binary.LittleEndian.AppendUint32(ggufStr("n"), 9)
	for i := 0; i < 8; i++ {
		nested = binary.LittleEndian.AppendUint32(nested, 9)
		nested = binary.LittleEndian.AppendUint64(nested, 1)
	}
	for _, tc := range []struct {
		name   string
		data   []byte
		sparse int64 // the file's size, when larger than data
		want   string
	}{
		{"an array longer than the header bound", header(0, 1, kvArr("a", 10, 1<<28)), 1 << 31, "the header is longer than"},
		{"an array count over the limit", header(0, 1, kvArr("a", 4, 1<<40)), 0, "exceeds limit"},
		{"a string length over the limit", header(0, 1, binary.LittleEndian.AppendUint64(nil, 1<<40)), 0, "exceeds limit"},
		{"too many metadata entries", header(0, 1<<40, nil), 0, "exceeds limit"},
		{"too many tensors", header(1<<20, 1, arch), 1 << 31, "tensor count 1048576 exceeds"},
		{"arrays nested too deeply", header(0, 1, nested), 0, "nested too deeply"},
		{"cut short", header(0, 1, nil), 0, "unexpected EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "m.gguf")
			if err := os.WriteFile(path, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.sparse > 0 {
				if err := os.Truncate(path, tc.sparse); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err := run([]string{"--model", path}, &out)
			if err == nil || out.Len() != 0 {
				t.Fatalf("accepted: %v %q", err, out.String())
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "m.gguf") || strings.Contains(err.Error(), dir) {
				t.Fatalf("error %q, want %q, the file's name and no folder", err, tc.want)
			}
		})
	}
}

// The bound on header bytes is over every shard together.
func TestHeaderBudgetIsOverAllShards(t *testing.T) {
	dir := t.TempDir()
	first := ""
	for i := 1; i <= 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("m-%05d-of-00003.gguf", i))
		if err := ggufgen.Write(p, ggufgen.Spec{}); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			first = p
		}
	}
	one, err := gguf.CheckHeader(first, maxHeaderBytes, maxTensors)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := read(first, "", 0, 3*one+1); err != nil {
		t.Fatalf("within the budget: %v", err)
	}
	if _, err := read(first, "", 0, 2*one+1); err == nil || !strings.Contains(err.Error(), "m-00003-of-00003.gguf: the header is longer than") {
		t.Fatalf("over the budget: %v", err)
	}
}

// Only the model and its shards are read: a folder, or a shard that links
// to a file elsewhere, is refused; a folder of links into one other folder
// (a download cache) works.
func TestReadsOnlyTheModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	write := func(p string) {
		t.Helper()
		if err := ggufgen.Write(p, ggufgen.Spec{}); err != nil {
			t.Fatal(err)
		}
	}
	link := func(to, from string) {
		t.Helper()
		if err := os.Symlink(to, from); err != nil {
			t.Fatal(err)
		}
	}
	models, other, blobs, cache := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	first := filepath.Join(models, "m-00001-of-00002.gguf")
	write(first)
	write(filepath.Join(other, "x"))
	link(filepath.Join(other, "x"), filepath.Join(models, "m-00002-of-00002.gguf"))
	if _, err := Read(first, "", 0); err == nil || err.Error() != "m-00002-of-00002.gguf: links out of the model's folder" {
		t.Fatalf("a shard linked elsewhere: %v", err)
	}
	if _, err := Read(models, "", 0); err == nil || strings.Contains(err.Error(), filepath.Dir(models)) {
		t.Fatalf("a folder: %v", err)
	}
	for i, b := range []string{"b1", "b2"} {
		write(filepath.Join(blobs, b))
		link(filepath.Join(blobs, b), filepath.Join(cache, fmt.Sprintf("m-%05d-of-00002.gguf", i+1)))
	}
	if f, err := Read(filepath.Join(cache, "m-00001-of-00002.gguf"), "", 0); err != nil || f.FileBytes == 0 {
		t.Fatalf("a folder of links: %+v %v", f, err)
	}
}
