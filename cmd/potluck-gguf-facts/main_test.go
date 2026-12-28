package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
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
					if (wantErr == nil) != (runErr == nil) || !strings.Contains(errb.String(), firstLine(wantErr)) {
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
	f := Facts{Schema: Schema, FileBytes: st.Size(), Shards: 1}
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

func firstLine(err error) string {
	if err == nil {
		return ""
	}
	s, _, _ := strings.Cut(err.Error(), "\n")
	return s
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
