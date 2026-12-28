package enginegolden

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// Environment of the live-snapshot run (see doc.go).
const (
	envProfiles = "POTLUCK_GOLDEN_PROFILES"
	envDir      = "POTLUCK_GOLDEN_DIR"
	envUpdate   = "POTLUCK_GOLDEN_UPDATE"
)

func TestGoldenFixtures(t *testing.T) {
	runGolden(t, filepath.Join("testdata", "fixture-profiles.json"), filepath.Join("testdata", "fixture.golden.json"))
}

func TestGoldenLive(t *testing.T) {
	in := os.Getenv(envProfiles)
	if in == "" {
		t.Skip(envProfiles + " is not set: no live snapshot to check")
	}
	dir := os.Getenv(envDir)
	if dir == "" {
		t.Fatal(envDir + " must name the folder of the live goldens")
	}
	runGolden(t, in, filepath.Join(dir, "live.golden.json"))
}

func runGolden(t *testing.T, input, golden string) {
	t.Helper()
	doc, unknown, err := llamacases.ReadProfiles(input)
	if err != nil {
		t.Fatal(err)
	}
	got, err := marshal(record(doc, unknown))
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(envUpdate) == "1" {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d bytes)", golden, len(got))
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (generate it with %s=1)", err, envUpdate)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if bytes.Equal(got, want) {
		return
	}
	var g, w any
	_ = json.Unmarshal(got, &g)
	_ = json.Unmarshal(want, &w)
	var diffs []string
	diff("", w, g, &diffs)
	if len(diffs) == 0 {
		diffs = append(diffs, "(the documents decode alike; the bytes differ)")
	}
	if len(diffs) > 60 {
		diffs = append(diffs[:60], fmt.Sprintf("... and %d more", len(diffs)-60))
	}
	t.Fatalf("output differs from %s:\n%s", golden, strings.Join(diffs, "\n"))
}

// Output, one per input.
type output struct {
	Unknown  []string               `json:"unknown_fields,omitempty"`
	Profiles map[string]*profileOut `json:"profiles"`
}

type profileOut struct {
	Spec     json.RawMessage        `json:"spec"`
	Error    string                 `json:"error,omitempty"`
	Profile  json.RawMessage        `json:"profile,omitempty"`
	Variants map[string]*variantOut `json:"variants,omitempty"`
}

type variantOut struct {
	WantHostDeviceLast *bool               `json:"want_host_device_last,omitempty"`
	HostLaunchArgs     []string            `json:"host_launch_args,omitempty"`
	Cases              map[string]*caseOut `json:"cases"`
}

type caseOut struct {
	Argv            []string            `json:"argv"`
	ArgvErr         string              `json:"argv_err,omitempty"`
	Command         string              `json:"command,omitempty"`
	Env             []string            `json:"env"`
	LocalDeviceLast bool                `json:"local_device_last"`
	DeviceOrder     []int               `json:"device_order"`
	Project         *projOut            `json:"project,omitempty"`
	Hosted          map[string]*projOut `json:"hosted,omitempty"`
	SplitFractions  []float64           `json:"split_fractions"`
	Shares          any                 `json:"remote_shares"`
	LoadTimeout     string              `json:"load_timeout"`
}

type projOut struct {
	Argv    []string `json:"argv,omitempty"`
	Devices []string `json:"devices,omitempty"`
	Order   []int    `json:"order,omitempty"`
	Err     string   `json:"err,omitempty"`
}

// marshal writes o as one JSON object with one entry per line, sorted by
// key, each value compact: "<profile>" (its spec, profile or error),
// "<profile> | <variant>" (what does not depend on the placement) and
// "<profile> | <variant> | <placement>". A difference then shows as the
// lines of the cases it touches.
func marshal(o *output) ([]byte, error) {
	flat := map[string]any{}
	if len(o.Unknown) > 0 {
		flat["unknown_fields"] = o.Unknown
	}
	for name, po := range o.Profiles {
		flat[name] = struct {
			Spec    json.RawMessage `json:"spec"`
			Error   string          `json:"error,omitempty"`
			Profile json.RawMessage `json:"profile,omitempty"`
		}{po.Spec, po.Error, po.Profile}
		for vn, vo := range po.Variants {
			flat[name+" | "+vn] = struct {
				WantHostDeviceLast *bool    `json:"want_host_device_last,omitempty"`
				HostLaunchArgs     []string `json:"host_launch_args,omitempty"`
			}{vo.WantHostDeviceLast, vo.HostLaunchArgs}
			for cn, co := range vo.Cases {
				flat[name+" | "+vn+" | "+cn] = co
			}
		}
	}
	keys := make([]string, 0, len(flat))
	for k := range flat {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, k := range keys {
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(flat[k])
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteString(": ")
		b.Write(vb)
		if i < len(keys)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// record runs every profile of doc, each validated alone with the
// document's settings and tiers, as a stored profile (its own extra_args
// and model path kept; every model file exists).
func record(doc *config.Document, unknown []string) *output {
	out := &output{Unknown: unknown, Profiles: map[string]*profileOut{}}
	for name, spec := range doc.Profiles {
		if spec == nil {
			spec = &config.ProfileSpec{}
		}
		po := &profileOut{}
		po.Spec, _ = json.Marshal(spec)
		out.Profiles[name] = po
		d := doc.Clone()
		d.Profiles = map[string]*config.ProfileSpec{name: spec}
		cfg, err := config.Build(d, config.Bootstrap{ModelsDir: "/models"}, config.Options{
			FileExists: func(string) bool { return true },
			KeepArgs:   map[string][]string{name: spec.ExtraArgs},
			KeepPaths:  map[string]string{name: spec.Model},
		})
		if err != nil {
			po.Error = err.Error()
			continue
		}
		p := cfg.Profiles[name]
		po.Profile, _ = json.Marshal(p)
		po.Variants = map[string]*variantOut{}
		for _, v := range variants {
			vc := *cfg
			v.apply(&vc.Defaults)
			po.Variants[v.name] = runVariant(*p, &vc)
		}
	}
	return out
}

// variants of the cluster settings the arg builders read.
var variants = []struct {
	name  string
	apply func(*config.Defaults)
}{
	{"configured", func(*config.Defaults) {}},
	{"alt", llamacases.AltSettings},
}

// runVariant runs p on every placement. A kind: command profile is run
// only where the scheduler can put it and only through what the scheduler
// calls for it: it is placed on the scheduler's machine alone
// (scheduler state.go localOnly), never projected (projection.go,
// projnow.go), never hosted on a node and never reordered (deviceorder.go
// outputHostOf), so its host launch args, projections and host device
// order are not part of its behaviour.
func runVariant(p core.Profile, cfg *config.Config) *variantOut {
	o := optionsFromConfig(cfg)
	command := p.Kind == core.KindCommand
	vo := &variantOut{Cases: map[string]*caseOut{}}
	if !command {
		w := wantHostDeviceLast(p, cfg.Defaults.HostDeviceFirst)
		vo.WantHostDeviceLast = &w
		vo.HostLaunchArgs = hostLaunchArgs(p, hostOptionsFromConfig(cfg))
	}
	for _, pc := range llamacases.Placements() {
		if command && pc.Name != "1-local" {
			continue
		}
		vo.Cases[pc.Name] = runCase(p, pc.Placement, o, cfg, !command)
	}
	return vo
}

func runCase(p core.Profile, pl core.Placement, o buildOptions, cfg *config.Config, llama bool) *caseOut {
	co := &caseOut{}
	argv, err := buildArgs(p, pl, 41000, o)
	co.Argv = argv
	if err != nil {
		co.ArgvErr = err.Error()
	} else {
		co.Command = renderCommand(argv)
	}
	co.Env = childEnv(p, pl)
	co.LocalDeviceLast = localDeviceLast(p, pl, o)
	co.DeviceOrder = deviceOrder(p, pl, o)
	if llama {
		bin := cfg.Defaults.FitParamsBin
		pa, pd, err := projectArgs(p, pl, o, bin)
		co.Project = &projOut{Argv: pa, Devices: pd, Err: llamacases.ErrText(err)}
		co.Hosted = map[string]*projOut{}
		last := len(pl.Nodes) - 1
		for _, h := range []struct {
			name     string
			host     int
			hostLast bool
		}{{"host0-first", 0, false}, {"host0-last", 0, true}, {"hostN-last", last, true}, {"host-out-of-range", len(pl.Nodes), false}} {
			a, d, ord, err := projectArgsHosted(p, pl, h.host, h.hostLast, cfg.Defaults.HostNoMmap, o, bin)
			co.Hosted[h.name] = &projOut{Argv: a, Devices: d, Order: ord, Err: llamacases.ErrText(err)}
		}
	}
	co.SplitFractions = splitFractions(p, pl)
	links := map[core.NodeID]float64{"node-a": 110, "node-b": 0, "node-c": 940, "node-d": 117.5}
	shares, lt := loadTimeout(p, pl, cfg.Defaults.CommandLoadTimeout, 10_000_000_000, func(id core.NodeID) float64 { return links[id] })
	co.Shares, co.LoadTimeout = shares, lt.String()
	return co
}

// diff appends the paths where got differs from want.
func diff(path string, want, got any, out *[]string) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: want %s, got %s", path, short(want), short(got)))
			return
		}
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		ks := make([]string, 0, len(keys))
		for k := range keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			diff(path+"/"+k, w[k], g[k], out)
		}
	default:
		if !reflect.DeepEqual(want, got) {
			*out = append(*out, fmt.Sprintf("%s: want %s, got %s", path, short(want), short(got)))
		}
	}
}

func short(v any) string {
	b, _ := json.Marshal(v)
	if len(b) > 400 {
		return string(b[:400]) + "..."
	}
	return string(b)
}
