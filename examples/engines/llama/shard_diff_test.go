package llama_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/gguf"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// shard_names is gguf.ShardPaths on catalog paths: names with and without
// the shard pattern, odd counts, an index past the count, counts out of
// range, wrong digit counts, non-ASCII digits, a line break, other
// suffixes. (Paths are clean, as a catalog path is: Go joins them with
// filepath.Join, which would also clean a "./" or "//".)
func TestShardNamesMatchGo(t *testing.T) {
	g, th := loadLib(t)
	names := []string{
		"m.gguf", "m", "a/b/m.gguf", "m-00001-of-00001.gguf", "m-00001-of-00003.gguf", "m-00002-of-00003.gguf",
		"dir/m-00003-of-00003.gguf", "m-00007-of-00003.gguf", "m-00000-of-00005.gguf", "a/b/c-00002-of-00012.gguf",
		"m-00001-of-00999.gguf", "m-00001-of-01000.gguf", "m-00001-of-00000.gguf", "m-00001-of-99999.gguf",
		"m-1-of-3.gguf", "m-000001-of-00003.gguf", "m-00001-of-0003.gguf", "m-0000a-of-00003.gguf", "m-00001-of-0000x.gguf",
		"m-00001-of-00003.GGUF", "m-00001-of-00003.gguf.part", "m_00001-of-00003.gguf", "m-00001_of-00003.gguf",
		"-00001-of-00002.gguf", "dir/-00001-of-00002.gguf", "x-y-00002-of-00004.gguf", "m-00001-of-00003-00002-of-00004.gguf",
		"x\n-00001-of-00002.gguf", "m-\u0661\u0662\u0663\u0664\u0665-of-00002.gguf", "-of-00002.gguf", ".gguf", "",
	}
	var d diffs
	for _, n := range names {
		want := []string{}
		for _, p := range gguf.ShardPaths(n) {
			want = append(want, filepath.ToSlash(p))
		}
		d.check(strconv.Quote(n), "shard_names", want, call(t, g, th, "shard_names", n))
	}
	d.report(t, len(names))
}

// dirHost is scriptHost with the catalog a real models folder: a file's
// size is its os.Stat size, a missing file or a folder is not in it.
type dirHost struct {
	scriptHost
	dir string
}

func (h *dirHost) FileSize(rel string) (int64, bool) {
	st, err := os.Stat(filepath.Join(h.dir, filepath.FromSlash(rel)))
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	return st.Size(), true
}

// shardCase is a models folder: files by path and size in bytes, and the
// file the profile names.
type shardCase struct {
	name  string
	model string
	files map[string]int64
}

// Out of the comparison, because the catalog cannot show them: a folder
// named like a shard (Go's os.Stat adds the folder's own size, 4 KiB on
// ext4) and a shard that is a link out of the models folder (Go follows
// it). The catalog refuses both (cmd/llm-scheduler modelFile), so
// model_bytes counts neither. TestShardedKnownDifferences pins the first.
var shardCases = []shardCase{
	{"one file, whole MiB", "m.gguf", map[string]int64{"m.gguf": 4096 << 20}},
	{"one file, a byte over a MiB", "m.gguf", map[string]int64{"m.gguf": 4096<<20 + 1}},
	{"one file, odd size", "m.gguf", map[string]int64{"m.gguf": 7*(1<<30) + 12345}},
	{"3 shards", "q/m-00001-of-00003.gguf", map[string]int64{"q/m-00001-of-00003.gguf": 4000<<20 + 3,
		"q/m-00002-of-00003.gguf": 4000<<20 + 5, "q/m-00003-of-00003.gguf": 1234567}},
	{"3 shards, named by the second", "q/m-00002-of-00003.gguf", map[string]int64{"q/m-00001-of-00003.gguf": 4000 << 20,
		"q/m-00002-of-00003.gguf": 4000<<20 + 5, "q/m-00003-of-00003.gguf": 999}},
	{"5 shards, one missing", "m-00001-of-00005.gguf", map[string]int64{"m-00001-of-00005.gguf": 9000<<20 + 1,
		"m-00002-of-00005.gguf": 9000 << 20, "m-00004-of-00005.gguf": 9000<<20 + 77, "m-00005-of-00005.gguf": 12}},
	{"index past the count: the floor", "m-00007-of-00003.gguf", map[string]int64{"m-00007-of-00003.gguf": 20000 << 20,
		"m-00001-of-00003.gguf": 10}},
	{"wrong digits: one file", "m-0001-of-0002.gguf", map[string]int64{"m-0001-of-0002.gguf": 2000<<20 + 1,
		"m-00002-of-00002.gguf": 1 << 30}},
	{"count over 999: one file", "m-00001-of-01000.gguf", map[string]int64{"m-00001-of-01000.gguf": 100<<20 + 3,
		"m-00002-of-01000.gguf": 1 << 30}},
}

// write lays c out in a new folder (sparse files) and returns it.
func (c shardCase) write(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for rel, size := range c.files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if strings.HasSuffix(rel, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err == nil {
			err = f.Truncate(size)
		}
		if err == nil {
			err = f.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// goFileBytes is the Go path's model size for the load timeout
// (ConfigNeeds, FileBytes) of a llama profile naming model in dir.
func goFileBytes(t *testing.T, dir, model string) int64 {
	t.Helper()
	cn := &scheduler.ConfigNeeds{Cfg: &config.Config{ModelsDir: dir}}
	info, err := cn.Need(&core.Profile{Name: "p", Kind: core.KindLlama, Model: model})
	if err != nil {
		t.Fatal(err)
	}
	return info.FileBytes
}

// model_bytes over a real models folder is FileBytes, and single.star's
// timeout without ready_timeout_s is Go's for that size on every link,
// with only the named file in the plan's files (the other shards are
// stat'ed, not named).
func TestShardedTimeoutMatchesGo(t *testing.T) {
	p := twinProfile(t)
	src := singleScript(t, nil)
	probe := `
load("@llama//llama.star", "model_bytes")

def plan(req, fleet):
    fail("model_bytes=%d" % model_bytes(files.path(req.options["model"])))
`
	var d diffs
	for _, c := range shardCases {
		dir := c.write(t)
		want := goFileBytes(t, dir, c.model)
		h := &dirHost{scriptHost: scriptHost{eng: llamaEngine(t)}, dir: dir}
		_, err := script.Run(context.Background(), probe, script.Request{Profile: "p", Model: "p", Options: map[string]string{"model": c.model}}, h, script.Limits{})
		got := int64(-1)
		if err != nil {
			if _, v, ok := strings.Cut(err.Error(), "model_bytes="); ok {
				got, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		d.check(c.name, "model_bytes", want, got)
		for _, link := range []float64{0, 0.09, 11, 117.5} {
			pl, _, facts, _ := singleFleet()
			facts[0].LinkMBs = link
			h.nodes = facts
			opts := singleOptions(p, 6841)
			opts["model"] = c.model
			delete(opts, "ready_timeout_s")
			plan, err := script.Run(context.Background(), src, script.Request{Profile: "twin", Model: "twin", Options: opts}, h, script.Limits{})
			if err != nil {
				t.Fatalf("%s, link %v: %v", c.name, link, err)
			}
			shares := instance.RemoteShares(engine.SplitFractions(engine.For(p), p, pl), pl, func(core.NodeID) float64 { return link })
			dur := instance.LoadTimeoutFor(want, shares)
			w := c.name + " | link " + strconv.FormatFloat(link, 'f', -1, 64)
			d.check(w, "ready_timeout_s", int((dur+time.Second-1)/time.Second), plan.ReadyTimeoutS)
			d.check(w, "files", []string{c.model}, slices.Clone(plan.Files))
		}
	}
	d.report(t, len(shardCases)*(1+4*2))
}

// A folder where a shard should be: Go counts its stat size, the library
// (through the catalog, which has no folders) does not. Kept visible here
// rather than in the differential (see shardCases).
func TestShardedKnownDifferences(t *testing.T) {
	c := shardCase{"a folder where a shard should be", "m-00001-of-00002.gguf", map[string]int64{"m-00001-of-00002.gguf": 3000<<20 + 9,
		"m-00002-of-00002.gguf/": 0}}
	dir := c.write(t)
	st, err := os.Stat(filepath.Join(dir, "m-00002-of-00002.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := goFileBytes(t, dir, c.model), int64(3000<<20+9)+st.Size(); got != want {
		t.Fatalf("Go counts %d, want the file plus the folder's %d bytes (%d): the Go rule changed, move the case into shardCases", got, st.Size(), want)
	}
	h := &dirHost{scriptHost: scriptHost{eng: llamaEngine(t)}, dir: dir}
	if _, ok := h.FileSize("m-00002-of-00002.gguf"); ok {
		t.Fatal("the catalog shows a folder")
	}
}
