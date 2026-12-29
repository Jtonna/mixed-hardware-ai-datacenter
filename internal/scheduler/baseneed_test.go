package scheduler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/placer"
)

// The planner's base need (R7.1): before a projection or a measurement,
// the need a llama profile is placed on is ConfigNeeds' figure unchanged,
// measured, with no table by count and the same at every device count.
// The llama library's need_of is compared with ConfigNeeds itself
// (examples/engines/llama/baseneed_diff_test.go); this pins that the
// planner's request carries exactly that figure.
func TestPlannerBaseNeedIsTheFileSize(t *testing.T) {
	for _, files := range []map[string]int64{
		{"m.gguf": 1},
		{"m.gguf": 4096 << 20},
		{"m.gguf": 4096<<20 + 1},
		{"m-00001-of-00002.gguf": 20000000000, "m-00002-of-00002.gguf": 16239364384},
	} {
		dir := t.TempDir()
		model := ""
		for name, size := range files {
			f, err := os.Create(filepath.Join(dir, name))
			if err == nil {
				err = f.Truncate(size)
			}
			if err == nil {
				err = f.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			if model == "" || name < model {
				model = name
			}
		}
		var total int64
		for _, s := range files {
			total += s
		}
		h := newHarness(t).nodes(ps5("a", 2, 60000))
		h.c.cfg.ModelsDir = dir
		h.c.needs = &ConfigNeeds{Cfg: h.c.cfg}
		h.llama("p", 0, func(p *core.Profile) { p.Model, p.Ctx = model, 8192 })
		h.viewChanged()
		p := h.c.cfg.Profiles["p"]
		want := placer.Measured(int((total + 1<<20 - 1) >> 20))
		req, info, err := h.c.request(p)
		if err != nil {
			t.Fatal(err)
		}
		if req.Need != want || info.Source != NeedFileSize || len(req.ByCount) != 0 {
			t.Fatalf("%v: request need %+v (source %q, %d by count), want %+v", files, req.Need, info.Source, len(req.ByCount), want)
		}
		for k := 1; k <= 8; k++ {
			if at, err := h.c.needAt(p, k); err != nil || at.Need != want {
				t.Fatalf("%v: need at %d devices %+v %v, want %+v", files, k, at.Need, err, want)
			}
		}
	}
}
