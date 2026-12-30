package llama_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.starlark.net/syntax"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/figures"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/profiles"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/tools/twin/cltable"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// profiles/figures.star, the script of a figures run (package figures): it
// measures with the build's tools and never gives a plan. Its answer,
// written into the options of the profile it measured, is what that
// profile's own script reserves, and only while the inputs stay the same.

// figHost is fitHost with the package's gguf-facts tool.
type figHost struct {
	fitHost
	factsErr error
	facts    []string // the arguments of the last gguf-facts run
	size     int64    // every model file's (0: scriptHost's)
}

const factsAnswer = `{"schema":"potluck-gguf-facts/1","file_bytes":1,"dequant_cell_bytes":8192,` +
	`"checkpoint":{"family":"windowed","cell_bytes":52690944,"estimate":false,"unknown":false},"lazy_input_mib":0}`

func (h *figHost) Probe(_ context.Context, _, _, tool string, args []string) ([]byte, error) {
	if tool != "gguf-facts" {
		return nil, errors.New("no such tool: " + tool)
	}
	h.facts = args
	return []byte(factsAnswer), h.factsErr
}

func (h *figHost) FileSize(rel string) (int64, bool) {
	if h.size > 0 {
		return h.size, true
	}
	return h.scriptHost.FileSize(rel)
}

// argOf is the value after flag in args.
func argOf(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// shareOf is a command line's --tensor-split as fractions of its sum.
func shareOf(args []string) string {
	var ws []float64
	sum := 0.0
	for _, w := range strings.Split(argOf(args, "--tensor-split"), ",") {
		f, _ := strconv.ParseFloat(w, 64)
		ws, sum = append(ws, f), sum+f
	}
	for i := range ws {
		ws[i] /= max(sum, 1e-9)
	}
	return fmt.Sprintf("%.3f", ws)
}

// figuresCase is a profile to measure: its own script and options, the
// fleet and the nodes to measure on.
type figuresCase struct {
	name  string
	src   string
	opts  map[string]string
	facts []script.NodeFacts
	on    []string
}

func figuresCases(t *testing.T) []figuresCase {
	p := twinProfile(t)
	_, _, one, _ := singleFleet()
	shared := slices.Clone(one)
	shared[0].SharedMemory = true
	_, group := groupFleet(3, false)
	_, sharedHost := groupFleet(3, true)
	any := groupOptions(p, []int{50, 50})
	delete(any, "host")
	any["host_from_group"] = "true"
	anyFacts := slices.Clone(sharedHost)
	for i := range anyFacts {
		anyFacts[i].Capabilities = anyFacts[0].Capabilities
	}
	whole := groupOptions(p, []int{1})
	delete(whole, "host")
	whole["host_from_group"] = "true"
	sp, s := splitProfile(t)
	_, _, sf, _ := splitFleet(s, true)
	so := splitOptions(sp, s, 40)
	var named []string
	for i := 1; so[fmt.Sprintf("node_%d", i)] != ""; i++ {
		named = append(named, so[fmt.Sprintf("node_%d", i)])
	}
	return []figuresCase{
		{"one node with its own memory", profiles.Single, singleOptions(p, 1), one, []string{singleNode}},
		{"one shared-memory node", profiles.Single, singleOptions(p, 1), shared, []string{singleNode}},
		{"a group, the host named", profiles.GroupSplit, groupOptions(p, evenSplit), group, []string{"host-pc", "zone-1", "zone-2"}},
		{"a group, the host shared memory too", profiles.GroupSplit, groupOptions(p, evenSplit), sharedHost, []string{"host-pc", "zone-1", "zone-2"}},
		{"a group, any host", profiles.GroupSplit, any, anyFacts, []string{"zone-1", "zone-2"}},
		{"a group, the whole model on one node", profiles.GroupSplit, whole, anyFacts, []string{"zone-1"}},
		{"a named split", profiles.Split, so, sf, named},
	}
}

// measureCase runs figures.star for c: pending first, then answered.
func measureCase(t *testing.T, c figuresCase) (figures.Result, *figHost) {
	t.Helper()
	opts := maps.Clone(c.opts)
	delete(opts, "build")
	for i, n := range c.on {
		opts[fmt.Sprintf("figures_node_%d", i+1)] = n
	}
	h := &figHost{fitHost: fitHost{scriptHost: scriptHost{nodes: c.facts, eng: llamaEngine(t)}}}
	req := script.Request{Profile: "p--figures", Model: "p--figures", Options: opts, Engines: map[string]string{"llama": "b1"}}
	p, err := script.Run(t.Context(), profiles.Figures, req, h, script.Limits{})
	if err != nil || len(p.Pending) != 1 || len(p.Roles) != 0 || len(h.reqs) != 1 {
		t.Fatalf("pending run: %+v %v (%d requests)", p, err, len(h.reqs))
	}
	var on []string
	for _, r := range h.reqs[0].Helpers {
		on = append(on, r.Node)
	}
	if !slices.Equal(on, c.on) || h.reqs[0].Tool != "llama-fit-params" {
		t.Fatalf("measures with %s on %v, want %v", h.reqs[0].Tool, on, c.on)
	}
	h.answered = fitAnswerFor(strings.Split(argOf(h.reqs[0].Args, "--device"), ","), 4096)
	p, err = script.Run(t.Context(), profiles.Figures, req, h, script.Limits{})
	var se *script.Error
	if !errors.As(err, &se) || se.Kind != script.KindFail || len(p.Roles) != 0 {
		t.Fatalf("answered run: %+v %v, want the figures as a fail", p, err)
	}
	res, ok, err := figures.ParseResult(se.Msg)
	if !ok || err != nil {
		t.Fatalf("%q: %v %v", se.Msg, ok, err)
	}
	return res, h
}

func (c figuresCase) withFigures(t *testing.T, res figures.Result) map[string]string {
	t.Helper()
	in := map[string]any{}
	for k, v := range c.opts {
		in[k] = v
	}
	out, err := res.Options(in, figuresOf(llamaEngine(t))["figures_digests"], true)
	if err != nil {
		t.Fatal(err)
	}
	opts := map[string]string{}
	for k, v := range out {
		opts[k] = fmt.Sprint(v)
	}
	return opts
}

func TestFiguresScriptMeasuresEveryForm(t *testing.T) {
	for _, c := range figuresCases(t) {
		t.Run(c.name, func(t *testing.T) {
			res, h := measureCase(t, c)
			if len(res.Parts) != len(c.on) || res.Build != "b1" {
				t.Fatalf("%+v", res)
			}
			if got := strings.Join(h.facts, " "); !strings.Contains(got, "{file:"+c.opts["model"]+"} --ctx-per-slot "+c.opts["ctx"]) {
				t.Errorf("gguf-facts ran with %q", got)
			}
			for i, p := range res.Parts {
				device := max(p.SelfMiB, p.ModelMiB+p.ContextMiB+p.ComputeMiB+p.OutputMiB)
				if sum := device + p.ScratchMiB + p.DequantMiB + p.CkptMiB + p.RuntimeMiB + p.HostMiB + p.FillMiB; p.TotalMiB != sum || p.ModelMiB <= 0 || p.RuntimeMiB != 128 {
					t.Errorf("part %d: total %d, its parts add up to %d: %+v", i+1, p.TotalMiB, sum, p)
				}
			}
			// the profile's own script with the figures in its options
			opts := c.withFigures(t, res)
			run := func(opts map[string]string, size int64) (script.Plan, error) {
				facts := slices.Clone(c.facts)
				for i := range facts { // room for any figure
					facts[i].FreeDeviceMiB, facts[i].FreeDeviceMiBIfEvicted, facts[i].FreeRAMMiB = 60000, 60000, 60000
				}
				return script.Run(t.Context(), c.src, script.Request{Profile: "p", Model: "p", Options: opts, Engines: map[string]string{"llama": "b1"}},
					&figHost{fitHost: fitHost{scriptHost: scriptHost{nodes: facts, eng: llamaEngine(t)}}, size: size}, script.Limits{})
			}
			pl, err := run(opts, 0)
			if err != nil {
				t.Fatalf("the profile refuses its own figures: %v", err)
			}
			for i, p := range res.Parts {
				// by part: a group's script may put it on another node
				j := slices.IndexFunc(pl.Roles, func(r script.Role) bool { return i == 0 && r.Serves || r.Name == "w"+strconv.Itoa(i) })
				if got := pl.Roles[j].Needs.DeviceMiB; got != p.TotalMiB {
					t.Errorf("part %d: the profile reserves %d, measured %d", i+1, got, p.TotalMiB)
				}
				if pl.Roles[j].Serves {
					if a, b := shareOf(pl.Roles[j].Args), shareOf(h.reqs[0].Args); a != b {
						t.Errorf("measured with the split %q, launched with %q", b, a)
					}
				}
			}
			// another input: refused by name; without the option: not checked
			for k, v := range map[string]string{"model": "another.gguf", "ctx": "1024", "parallel": "3", "kv_quant": "f16", "flash_attn": "", "extra_arg_1": "--other",
				"weight_1": "7", "n_layer": "41", "size": ""} {
				o, size := maps.Clone(opts), int64(0)
				switch k {
				case "size":
					size = 4096<<20 + 1
				case "flash_attn":
					o[k] = map[string]string{"true": "false", "false": "true"}[o[k]]
				case "extra_arg_1":
					if o[k] == "" {
						n := 1
						for ; o["extra_arg_"+strconv.Itoa(n)] != ""; n++ {
						}
						k = "extra_arg_" + strconv.Itoa(n)
					}
					o[k] = v
				case "weight_1", "n_layer":
					if o[k] == "" || k == "weight_1" && len(c.on) == 1 {
						continue
					}
					o[k] = v
				default:
					o[k] = v
				}
				if _, err := run(o, size); err == nil || !strings.Contains(err.Error(), "run twin figures <profile> --apply") {
					t.Errorf("%s changed: %v, want a refusal", k, err)
				}
				delete(o, "figures_for")
				if _, err := run(o, size); err != nil {
					t.Errorf("%s changed, no figures_for: %v", k, err)
				}
			}
		})
	}
}

// What else the figures hold for: the host's kind of memory and the cluster
// settings that go into them. A setting that enters no figure of the form
// refuses nothing.
func TestFiguresHoldForHostKindAndSettings(t *testing.T) {
	const checked = "run twin figures <profile> --apply"
	const own = "--ctx-checkpoints-device"
	cases := figuresCases(t)
	for _, c := range figuresCases(t) { // and without the profile's own flag, so the setting counts
		c.name, c.opts = c.name+", no flag of its own", maps.Clone(c.opts)
		var args []string
		for i := 1; c.opts["extra_arg_"+strconv.Itoa(i)] != ""; i++ {
			args = append(args, c.opts["extra_arg_"+strconv.Itoa(i)])
			delete(c.opts, "extra_arg_"+strconv.Itoa(i))
		}
		i := slices.Index(args, own)
		if i < 0 {
			t.Fatalf("%s: no %s to take out", c.name, own)
		}
		for j, a := range slices.Delete(args, i, i+2) {
			c.opts["extra_arg_"+strconv.Itoa(j+1)] = a
		}
		cases = append(cases, c)
	}
	for _, c := range cases {
		res, _ := measureCase(t, c)
		opts := c.withFigures(t, res)
		split := opts["weight_1"] != ""
		sharedHost := c.facts[slices.IndexFunc(c.facts, func(n script.NodeFacts) bool { return n.ID == c.on[0] })].SharedMemory
		run := func(what string, change func([]script.NodeFacts) []script.NodeFacts, es map[string]any, refused bool) {
			t.Helper()
			facts := slices.Clone(c.facts)
			for i := range facts {
				facts[i].FreeDeviceMiB, facts[i].FreeDeviceMiBIfEvicted, facts[i].FreeRAMMiB = 60000, 60000, 60000
			}
			if change != nil {
				facts = change(facts)
			}
			src := c.src
			if len(opts["node_1"]) > 0 { // split.star runs on its table alone
				for k, v := range es {
					old := src
					src = regexp.MustCompile(`"`+k+`": \w+,`).ReplaceAllString(src, fmt.Sprintf(`"%s": %s,`, k, map[string]string{"true": "True"}[fmt.Sprint(v)]+strings.TrimPrefix(fmt.Sprint(v), "true")))
					if src == old {
						t.Fatalf("%s: no %s in the table", c.name, k)
					}
				}
			}
			req := script.Request{Profile: "p", Model: "p", Options: opts, Engines: map[string]string{"llama": "b1"}, EngineSettings: map[string]map[string]any{"llama": es}}
			_, err := script.Run(t.Context(), src, req, &figHost{fitHost: fitHost{scriptHost: scriptHost{nodes: facts, eng: llamaEngine(t)}}}, script.Limits{})
			if refused != (err != nil && strings.Contains(err.Error(), checked)) || !refused && err != nil {
				t.Errorf("%s: %s: %v, want refused %v", c.name, what, err, refused)
			}
		}
		run("as measured", nil, nil, false)
		run("the host has the other kind of memory", func(f []script.NodeFacts) []script.NodeFacts {
			for i := range f {
				if f[i].ID == c.on[0] {
					f[i].SharedMemory = !f[i].SharedMemory
				}
			}
			return f
		}, nil, true)
		run("fill reserve", nil, map[string]any{"fill_reserve_kib_per_token": int64(16)}, true)
		run("device checkpoints", nil, map[string]any{"ctx_checkpoints_device": int64(5)}, strings.HasSuffix(c.name, "own"))
		run("device overhead", nil, map[string]any{"device_overhead_mib": int64(300)}, true)
		run("no mmap", nil, map[string]any{"host_no_mmap": true}, true)
		run("host overhead", nil, map[string]any{"host_overhead_mib": int64(3000)}, sharedHost)
		run("counted host memory", nil, map[string]any{"count_host_memory": true}, split && sharedHost)
		run("host device first", nil, map[string]any{"host_device_first": true}, len(c.on) > 1)
		run("a setting of no figure", nil, map[string]any{"checkpoint_near_min_step": int64(512)}, false)
	}
}

// A file the extra arguments name, whatever the option and the spelling, is
// held by its size: another one under the same name refuses the figures.
func TestFiguresHoldForFilesTheArgumentsName(t *testing.T) {
	_, _, facts, _ := singleFleet()
	p := twinProfile(t)
	run := func(files map[string]int64, recorded string, args ...string) error {
		opts := singleOptions(p, 1)
		for k := range opts {
			if strings.HasPrefix(k, "extra_arg_") {
				delete(opts, k)
			}
		}
		for i, a := range args {
			opts["extra_arg_"+strconv.Itoa(i+1)] = a
		}
		delete(opts, "figures_for")
		if recorded != "" {
			opts["figures_for"] = recorded
		}
		files[p.Model] = 4096 << 20
		req := script.Request{Profile: "p", Model: "p", Options: opts, Engines: map[string]string{"llama": "b1"}}
		_, err := script.Run(t.Context(), profiles.Single, req, &scriptHost{nodes: facts, eng: llamaEngine(t), files: files}, script.Limits{})
		return err
	}
	now := regexp.MustCompile(`now ([0-9a-f]{16})\)`)
	const refused = "a file they name"
	for _, c := range []struct {
		name string
		args []string
	}{
		{"a draft by its name", []string{"-md", "drafts/d.gguf"}},
		{"a draft as {file:}", []string{"--model-draft", "{file:drafts/d.gguf}"}},
		{"under the models folder", []string{"--model-draft", "{models}/drafts/d.gguf"}},
		{"an absolute path", []string{"-md", "/srv/models/drafts/d.gguf"}},
		{"with a leading ./", []string{"-md", "./drafts/d.gguf"}},
		{"with /./ inside", []string{"-md", "drafts/././d.gguf"}},
		{"back through a folder", []string{"-md", "drafts/a/../d.gguf"}},
		{"./ and back", []string{"-md", "./a/../drafts/d.gguf"}},
		{"back, under the models folder", []string{"-md", "{models}/a/../drafts/d.gguf"}},
		{"back, in an absolute path", []string{"-md", "/srv/models/drafts/a/../d.gguf"}},
		{"a doubled /", []string{"-md", "drafts//d.gguf"}},
		{"--flag=value", []string{"--mmproj=drafts/d.gguf"}},
		{"an adapter with its scale", []string{"--lora-scaled", "a.gguf:0.5,drafts/d.gguf:0.25"}},
		{"an option nobody listed", []string{"--some-new-file", "drafts/d.gguf"}},
		{"in shards", []string{"-md", "drafts/s-00001-of-00002.gguf"}},
	} {
		files := func(size int64) map[string]int64 {
			return map[string]int64{"drafts/d.gguf": size, "a.gguf": 7, "drafts/s-00001-of-00002.gguf": 5, "drafts/s-00002-of-00002.gguf": size}
		}
		m := now.FindStringSubmatch(fmt.Sprint(run(files(100), "0000000000000000", c.args...)))
		if m == nil {
			t.Fatalf("%s: another hash is not refused", c.name)
		}
		if err := run(files(100), m[1], c.args...); err != nil && strings.Contains(err.Error(), refused) {
			t.Errorf("%s: the same file is refused: %v", c.name, err)
		}
		if err := run(files(101), m[1], c.args...); err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("%s: a file of another size under the same name: %v, want a refusal", c.name, err)
		}
		if err := run(files(101), "", c.args...); err != nil && strings.Contains(err.Error(), refused) {
			t.Errorf("%s: no figures_for, and refused: %v", c.name, err)
		}
	}
	// arguments that name no file, however odd, stop no load
	odd := []string{"--ctx-checkpoints", "8", "--temp", "0.7", "--x", "", "--kw", `{"a":"b/c","d":[1,2]}`, "--y", "../up.gguf", "--z", "a:b:c,,/"}
	many := ""
	for i := range 700 { // more names than are looked at
		many += fmt.Sprintf("%x,", i+4096)[:4] + ","
	}
	if err := run(map[string]int64{}, "", odd...); err != nil {
		t.Errorf("odd arguments: %v", err)
	}
	// out of the models folder: ignored, though a file of that name is in it
	for _, a := range []string{"../d.gguf", "a/../../d.gguf", "{models}/../d.gguf", "./../d.gguf"} {
		var got []string
		for _, size := range []int64{100, 101} {
			m := now.FindStringSubmatch(fmt.Sprint(run(map[string]int64{"d.gguf": size}, "0000000000000000", "-md", a)))
			if m == nil {
				t.Fatalf("%s: another hash is not refused", a)
			}
			got = append(got, m[1])
		}
		if err := run(map[string]int64{"d.gguf": 100}, got[0], "-md", a); got[0] != got[1] || err != nil {
			t.Errorf("%s: looked up (%v), or an error: %v", a, got, err)
		}
	}
	// more names than are looked up: refused with figures_for, wherever the
	// file stands; without it the load goes on
	const capped = "more than 256 file lookups"
	for name, args := range map[string][]string{
		"a long list":                       append(odd, "--w", many[:3000]),
		"a draft after a long list":         {"--w", many[:3000], "-md", "drafts/d.gguf"},
		"a draft at the end of a long list": {"--w", many[:3000] + ",drafts/d.gguf"},
	} {
		files := map[string]int64{"drafts/d.gguf": 100}
		if err := run(files, "0000000000000000", args...); err == nil || !strings.Contains(err.Error(), capped) {
			t.Errorf("%s: %v, want a refusal that names the cap", name, err)
		}
		if err := run(files, "", args...); err != nil {
			t.Errorf("%s, no figures_for: %v", name, err)
		}
	}
	// and a figures run gives no figures it could not check later
	c := figuresCases(t)[0]
	c.opts = maps.Clone(c.opts)
	i := 1
	for c.opts["extra_arg_"+strconv.Itoa(i)] != "" {
		i++
	}
	c.opts["extra_arg_"+strconv.Itoa(i)], c.opts["extra_arg_"+strconv.Itoa(i+1)] = "--w", many[:3000]
	delete(c.opts, "build")
	c.opts["figures_node_1"] = c.on[0]
	h := &figHost{fitHost: fitHost{scriptHost: scriptHost{nodes: c.facts, eng: llamaEngine(t), files: map[string]int64{p.Model: 4096 << 20}}}}
	req := script.Request{Profile: "p--figures", Model: "p--figures", Options: c.opts, Engines: map[string]string{"llama": "b1"}}
	if _, err := script.Run(t.Context(), profiles.Figures, req, h, script.Limits{}); err == nil || !strings.Contains(err.Error(), capped) {
		t.Errorf("a figures run over the cap: %v", err)
	}
}

// One answer by hand: a node with its own memory, the tool's figures, one
// device-held checkpoint setting and the runtime.
func TestFiguresScriptOneNodeByHand(t *testing.T) {
	c := figuresCases(t)[0]
	c.opts = map[string]string{"model": "m.gguf", "ctx": "8192", "parallel": "2", "flash_attn": "true", "node": singleNode,
		"extra_arg_1": "--ctx-checkpoints-device", "extra_arg_2": "3"}
	res, _ := measureCase(t, c)
	// 4000 of the model, 100 of context, 50 of compute; 3 x 2 checkpoints of
	// 50.25 MiB; f16 cells need no dequant buffer
	p := res.Parts[0]
	if p.SelfMiB != 4150 || p.CkptMiB != 302 || p.RuntimeMiB != 128 || p.HostMiB != 0 || p.TotalMiB != 4150+302+128+p.DequantMiB {
		t.Fatalf("%+v", p)
	}
	if res.HostProcessMiB != 116 {
		t.Fatalf("host process %d MiB, the tool said 116", res.HostProcessMiB)
	}
	o := c.withFigures(t, res)
	for k, want := range map[string]string{"device_mib": fmt.Sprint(p.TotalMiB), "buffers_mib": "4150", "buffers_device_mib": "4150",
		"ckpt_family": "windowed", "ckpt_cell_mib": "50.25", "ckpt_unknown": "false", "figures_build": "b1", "ctx": "8192"} {
		if o[k] != want {
			t.Errorf("%s = %q, want %q", k, o[k], want)
		}
	}
}

// Every way out of figures.star is a failure or "still measuring": the
// script calls plan nowhere, not even under another name, so no answer of
// its tools and no options can make it load a model.
func TestFiguresScriptHasNoPlanCall(t *testing.T) {
	f, err := (&syntax.FileOptions{}).Parse("figures.star", profiles.Figures, 0)
	if err != nil {
		t.Fatal(err)
	}
	uses, entry := 0, 0
	syntax.Walk(f, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.DefStmt:
			if x.Name.Name == "plan" {
				entry++
			}
		case *syntax.Ident:
			if x.Name == "plan" {
				uses++
			}
		}
		return true
	})
	if entry != 1 || uses != 1 { // the entry point's own name
		t.Fatalf("plan is named %d time(s) with %d definition(s), want the definition alone", uses, entry)
	}
	c := figuresCases(t)[0]
	h := &figHost{fitHost: fitHost{scriptHost: scriptHost{nodes: c.facts, eng: llamaEngine(t)}}, factsErr: errors.New("exit status 1")}
	run := func(opts map[string]string) (script.Plan, error) {
		return script.Run(t.Context(), profiles.Figures, script.Request{Profile: "x", Options: opts, Engines: map[string]string{"llama": "b1"}}, h, script.Limits{})
	}
	opts := maps.Clone(c.opts)
	delete(opts, "build")
	for _, c := range []struct { // one after another, each on the last one's state
		name   string
		change func()
	}{
		{"no node", func() {}},
		{"facts failed", func() { opts["figures_node_1"] = singleNode }},
		{"fit's garbage", func() { h.factsErr, h.answered = nil, `{"schema":"other"}` }},
		{"too many nodes", func() { opts["figures_node_2"] = singleNode }},
	} {
		name := c.name
		c.change()
		if pl, err := run(opts); err == nil && len(pl.Pending) == 0 || len(pl.Roles) != 0 {
			t.Fatalf("%s: %+v %v", name, pl, err)
		} else if _, ok, _ := figures.ParseResult(fmt.Sprint(err)); ok {
			t.Fatalf("%s: figures without an answer", name)
		}
	}
}

// The CL table as committed is Potluck's defaults, and holds every setting
// that the script or the library code it reaches reads.
func TestFiguresScriptSettings(t *testing.T) {
	cfg := &config.Config{Defaults: config.DefaultDefaults(), Logs: config.DefaultLogs()}
	settings := map[string]any{}
	for _, f := range config.SettingFields(config.ScopeSettings) {
		settings[f.Key] = config.SettingValue(cfg, f.Scope, f.Key)
	}
	src, err := cltable.ForTwin(profiles.Figures, lib.Llama, settings, nil, figures.OwnMachineSettings...)
	if err != nil {
		t.Fatal(err)
	}
	if src != profiles.Figures {
		t.Errorf("figures.star's CL table is not the default settings, which are:\n%s", src[strings.Index(src, "\nCL = {"):strings.Index(src, "\n}\n")])
	}
}
