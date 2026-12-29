package llama_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// R7.1: the base need of a llama profile, as the library gives it to
// fleet.place, against the Go path's (scheduler ConfigNeeds, the need the
// planner starts from before a projection or a measurement): the model
// file's size, every shard, in MiB rounded up, a measured figure, the same
// for every device count.

// exportModels is testdata/export-llama-models.json: every kind llama
// profile of the 29 Dec export, by model file, with the file sizes.
type exportModels struct {
	Models []struct {
		Model    string           `json:"model"`
		Files    map[string]int64 `json:"files"`
		Sizes    string           `json:"sizes"`
		Profiles []struct {
			Ctx      int `json:"ctx"`
			Parallel int `json:"parallel"`
		} `json:"profiles"`
	} `json:"models"`
}

// needProbe is a script that answers with need_of's figures.
const needProbe = `
load("@llama//llama.star", "need_of")

def plan(req, fleet):
    n = need_of(req.options, files.path(req.options["model"]))
    fail("need=%d keys=%s" % (n["need_mib"], ",".join(sorted(n.keys()))))
`

// libNeed is need_of over the models folder dir for a profile with opts.
func libNeed(t *testing.T, dir string, opts map[string]string) map[string]any {
	t.Helper()
	h := &dirHost{scriptHost: scriptHost{eng: llamaEngine(t)}, dir: dir}
	_, err := script.Run(context.Background(), needProbe, script.Request{Profile: "p", Model: "p", Options: opts}, h, script.Limits{})
	if err == nil {
		t.Fatal("the probe did not answer")
	}
	_, v, ok := strings.Cut(err.Error(), "need=")
	mib, keys, ok2 := strings.Cut(strings.TrimSpace(v), " keys=")
	n, err2 := strconv.ParseInt(mib, 10, 64)
	if !ok || !ok2 || err2 != nil {
		t.Fatalf("need_of: %v", err)
	}
	return map[string]any{"need_mib": n, "keys": keys}
}

// goNeed is ConfigNeeds' need of a llama profile naming model in dir.
func goNeed(t *testing.T, dir string, p core.Profile) scheduler.NeedInfo {
	t.Helper()
	cn := &scheduler.ConfigNeeds{Cfg: &config.Config{ModelsDir: dir}}
	p.Name, p.Kind = "p", core.KindLlama
	info, err := cn.Need(&p)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// wantNeed is what need_of must answer for Go's info: need_mib and
// nothing else (no margin_permille: Go's figure is measured, and the same
// for every device count, so no table).
func wantNeed(t *testing.T, info scheduler.NeedInfo) map[string]any {
	t.Helper()
	if !info.Need.Measured || info.DeviceMiB != 0 {
		t.Fatalf("Go's base need %+v is not a measured flat figure: the Go rule changed", info)
	}
	return map[string]any{"need_mib": int64(info.Need.MiB), "keys": "need_mib"}
}

func optsOf(p core.Profile) map[string]string {
	return map[string]string{"model": p.Model, "ctx": strconv.Itoa(p.Ctx), "parallel": strconv.Itoa(p.Parallel)}
}

// TestBaseNeedMatchesGoOnTheExport: every kind llama profile of the 29 Dec
// export, on files of the recorded sizes (sharded where the model is).
func TestBaseNeedMatchesGoOnTheExport(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "export-llama-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc exportModels
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var d diffs
	profiles, sharded := 0, 0
	for _, m := range doc.Models {
		dir := shardCase{name: m.Model, model: m.Model, files: m.Files}.write(t)
		if len(m.Files) > 1 {
			sharded++
		}
		for i, pr := range m.Profiles {
			p := core.Profile{Model: m.Model, Ctx: pr.Ctx, Parallel: pr.Parallel}
			info := goNeed(t, dir, p)
			if info.Source != scheduler.NeedFileSize {
				t.Fatalf("%s: Go's base need comes from %q, not the file size: the Go rule changed", m.Model, info.Source)
			}
			d.check(fmt.Sprintf("%s #%d (%s)", m.Model, i+1, m.Sizes), "need_of", wantNeed(t, info), libNeed(t, dir, optsOf(p)))
			profiles++
		}
	}
	if profiles != 88 || len(doc.Models) != 12 || sharded != 1 {
		t.Fatalf("%d profiles over %d models (%d sharded): the fixture changed", profiles, len(doc.Models), sharded)
	}
	d.report(t, 88)
}

// needSizes are the model sizes the fixture profiles are laid out on:
// whole MiB, a byte over, a byte under, odd tails.
var needSizes = []int64{1, 1 << 20, 1<<20 + 1, 4096<<20 - 1, 4096 << 20, 7*(1<<30) + 12345, 46556959936}

// TestBaseNeedMatchesGoOnTheFixtures: every profile of the R7 branch's
// fixtures (llama ones), each on every size, and every shard layout.
func TestBaseNeedMatchesGoOnTheFixtures(t *testing.T) {
	cases, _ := profileCases(t)
	var d diffs
	n := 0
	for _, c := range cases {
		if c.p.Kind != core.KindLlama {
			continue
		}
		for _, size := range needSizes {
			model := filepath.ToSlash(c.p.Model)
			dir := shardCase{name: c.name, model: model, files: map[string]int64{model: size}}.write(t)
			p := c.p
			p.Model = model
			d.check(fmt.Sprintf("%s/%s | %d bytes", c.input, c.name, size), "need_of", wantNeed(t, goNeed(t, dir, p)), libNeed(t, dir, optsOf(p)))
			n++
		}
	}
	for _, sc := range shardCases {
		dir := sc.write(t)
		p := core.Profile{Model: sc.model, Ctx: 4096}
		d.check(sc.name, "need_of", wantNeed(t, goNeed(t, dir, p)), libNeed(t, dir, optsOf(p)))
		n++
	}
	if n < 500 {
		t.Fatalf("only %d comparisons: the fixtures shrank", n)
	}
	d.report(t, n)
}

// TestPerDeviceCostMatchesTheSetting: per_device_cost_mib is the Go
// perDeviceCost (needcount.go): defaults.device_overhead_mib, never below 0.
func TestPerDeviceCostMatchesTheSetting(t *testing.T) {
	g, th := loadLib(t)
	var d diffs
	for _, v := range []int{-300, -1, 0, 1, 300, 1024} {
		d.check(strconv.Itoa(v), "per_device_cost_mib", max(v, 0), call(t, g, th, "per_device_cost_mib", kv{}.with("device_overhead_mib", v)))
	}
	d.check("unset", "per_device_cost_mib", 0, call(t, g, th, "per_device_cost_mib", kv{}))
	d.report(t, 7)
}
