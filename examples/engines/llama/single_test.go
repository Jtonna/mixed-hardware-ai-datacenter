package llama_test

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamacases"
)

// profiles/single.star, the script twin of a kind: llama profile hosted on
// one node, against the Go path: for every profile of the committed
// fixtures (and the export, when set), under every settings variant, the
// launch the script's options give equals the Go host launch on the same
// one-node placement, through the real agent launch manager (program, argv
// and environment; port, key file and program folder are the agent's own
// on both paths).

const singlePath = "profiles/single.star"

// singleNode is the one node of the twin's placement, a discrete GPU.
const singleNode = "node-a"

// singleScript is profiles/single.star with its CL table replaced by cfg's
// settings (nil: the script as committed).
func singleScript(t *testing.T, cfg *config.Config) string {
	t.Helper()
	b, err := os.ReadFile(singlePath)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if cfg == nil {
		return src
	}
	i := strings.Index(src, "\nCL = {\n")
	j := strings.Index(src[i+1:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatalf("%s: no CL = {...} table to replace", singlePath)
	}
	return src[:i+1] + "CL = " + literal(clDict(cfg)) + src[i+1+j+2:]
}

// singleOptions are the twin's options for p.
func singleOptions(p core.Profile, deviceMiB int) map[string]string {
	o := map[string]string{"model": p.Model, "ctx": strconv.Itoa(p.Ctx), "flash_attn": strconv.FormatBool(p.FlashAttn),
		"build": "b1", "node": singleNode, "device_mib": strconv.Itoa(deviceMiB), "ready_timeout_s": "435",
		// made on llamaEngine's b1 (figures_test.go figuresOf)
		"figures_build": "b1", "figures_digests": "linux-x86_64-cuda=build:b1,linux-x86_64-vulkan=build:b1"}
	if p.Parallel > 0 {
		o["parallel"] = strconv.Itoa(p.Parallel)
	}
	if p.KVQuant != "" {
		o["kv_quant"] = p.KVQuant
	}
	for i, a := range p.ExtraArgs {
		o[fmt.Sprintf("extra_arg_%d", i+1)] = a
	}
	return o
}

// singleFleet is the twin's one-node placement as the Go path and the
// script see it.
func singleFleet() (core.Placement, []agentrender.Node, []script.NodeFacts, map[string]string) {
	pl := core.Placement{Host: singleNode, Nodes: []core.PlacedNode{llamacases.Remote(singleNode, 11, 7518)}}
	an, facts := fleetOf(pl, false)
	pl.Nodes[0].Addr = fmt.Sprintf("%s:%d", an[0].Bind, agentrender.Port)
	return pl, an, facts, map[string]string{singleNode: pl.Nodes[0].Addr}
}

func runSingle(t *testing.T, src string, opts map[string]string, facts []script.NodeFacts) (script.Plan, error) {
	t.Helper()
	return runSinglePinned(t, src, opts, facts, nil)
}

func runSinglePinned(t *testing.T, src string, opts map[string]string, facts []script.NodeFacts, pins map[string]string) (script.Plan, error) {
	t.Helper()
	return script.Run(context.Background(), src, script.Request{Profile: "twin", Model: "twin", Options: opts, Engines: pins},
		&scriptHost{nodes: facts, eng: llamaEngine(t)}, script.Limits{})
}

// The build comes from the profile's engines pin (the way for new twins),
// or from the build option (twins made before pins), or both when they
// agree; a build option that disagrees with the pin is refused.
func TestSingleBuildFromThePin(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	pinned := map[string]string{"llama": "b1"}
	for _, c := range []struct {
		name   string
		option string // "": no build option
		pins   map[string]string
		says   string // "": plans with build b1
	}{
		{"pin only", "", pinned, ""},
		{"build option only", "b1", nil, ""},
		{"both, equal", "b1", pinned, ""},
		{"neither: refused, never the active build", "", nil, "pin the llama build: engines: {llama: <build>} in the profile (or the old build option)"},
		{"both, unequal", "b2", pinned, `build "b2" of engine "llama" is not the build the profile pins`},
	} {
		t.Run(c.name, func(t *testing.T) {
			opts := singleOptions(p, 6841)
			delete(opts, "build")
			if c.option != "" {
				opts["build"] = c.option
			}
			pl, err := runSinglePinned(t, singleScript(t, nil), opts, facts, c.pins)
			switch {
			case c.says != "":
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("got %v, want a refusal saying %q", err, c.says)
				}
			case err != nil:
				t.Fatal(err)
			case pl.Roles[0].Build != "b1":
				t.Fatalf("build %s", pl.Roles[0].Build)
			}
		})
	}
}

func TestSingleMatchesGo(t *testing.T) {
	cases, skipped := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	var d diffs
	started := map[string]int{}
	for _, c := range cases {
		pl, an, facts, addrOf := singleFleet()
		where := c.String()
		if err := root.ModelFile(an[0].ID, c.p.Model); err != nil {
			t.Fatal(err)
		}
		hreq, _ := goHostRequests(c.p, pl, c.cfg, intp(0))
		want, wantRef := root.Launch(an[0], hreq)
		reqs, err := scriptRequests(singleScript(t, c.cfg), script.Request{Profile: "twin", Model: "twin", Options: singleOptions(c.p, 6841)},
			&scriptHost{nodes: facts, eng: llamaEngine(t)}, addrOf)
		if err != nil {
			d.check(where, "script", "a plan", err.Error())
			continue
		}
		req, ok := reqs[singleNode]
		if !ok || len(reqs) != 1 {
			d.check(where, "roles", "one role on "+singleNode, len(reqs))
			continue
		}
		got, ref := root.Launch(an[0], req)
		d.check(where, "refusal", wantRef, ref)
		d.check(where, "program", want.Program, got.Program)
		d.check(where, "argv", want.Args, got.Args)
		d.check(where, "env", want.Env, got.Env)
		if ref == "" && wantRef == "" && len(got.Args) > 0 && slices.Equal(want.Args, got.Args) {
			started[c.input+"/"+c.name]++
		}
	}
	t.Logf("%d profile x variant cases, started alike %d profiles; skipped %v", len(cases), len(started), skipped)
	// the shapes this script exists for must have been compared and started
	names := []string{"llama-fixture/twin-single-node", "llama-fixture/extra-managed-dup", "llama-fixture/extra-mixed"}
	for name := range draftCases {
		names = append(names, "llama-fixture/"+name)
	}
	for _, name := range names {
		if started[name] != len(variants) {
			t.Errorf("%s started alike under %d of %d settings variants", name, started[name], len(variants))
		}
	}
	// what the committed fixtures give: fewer means cases vanished
	if least := 58; len(started) < least {
		t.Fatalf("%d profiles started alike, want at least %d: the test's input shrank", len(started), least)
	}
	d.report(t, 464)
}

// The committed CL table is Potluck's defaults: with the default settings
// the unmodified script renders what Go renders.
func TestSingleDefaultsAreConfigDefaults(t *testing.T) {
	cases, _ := profileCases(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	var d diffs
	for _, c := range cases {
		if c.input != "llama-fixture" || c.name != "twin-single-node" || c.variant != "configured" {
			continue
		}
		cfg := *c.cfg
		cfg.Defaults = config.DefaultDefaults()
		pl, an, facts, addrOf := singleFleet()
		if err := root.ModelFile(an[0].ID, c.p.Model); err != nil {
			t.Fatal(err)
		}
		hreq, _ := goHostRequests(c.p, pl, &cfg, intp(0))
		want, _ := root.Launch(an[0], hreq)
		reqs, err := scriptRequests(singleScript(t, nil), script.Request{Profile: "twin", Model: "twin", Options: singleOptions(c.p, 6841)},
			&scriptHost{nodes: facts, eng: llamaEngine(t)}, addrOf)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := root.Launch(an[0], reqs[singleNode])
		d.check(c.String(), "argv", want.Args, got.Args)
		d.check(c.String(), "env", want.Env, got.Env)
	}
	d.report(t, 2)
}

// twinProfile is the fixture profile shaped like the first twin.
func twinProfile(t *testing.T) core.Profile {
	t.Helper()
	cases, _ := profileCases(t)
	for _, c := range cases {
		if c.input == "llama-fixture" && c.name == "twin-single-node" {
			return c.p
		}
	}
	t.Fatal("no twin-single-node profile in testdata/profiles.json")
	return core.Profile{}
}

// The plan: extra_args last, byte for byte and in order, the managed
// --ctx-checkpoints-device replaced by the profile's (one occurrence); the
// need and timeout from the options; host RAM only when given.
func TestSinglePlan(t *testing.T) {
	p := twinProfile(t)
	_, _, facts, _ := singleFleet()
	for _, ram := range []string{"", "10311"} {
		opts := singleOptions(p, 6841)
		if ram != "" {
			opts["ram_mib"] = ram
		}
		pl, err := runSingle(t, singleScript(t, nil), opts, facts)
		if err != nil {
			t.Fatal(err)
		}
		if len(pl.Roles) != 1 || pl.Roles[0].Node != singleNode || !pl.Roles[0].Serves || pl.Roles[0].Program != "llama-server" {
			t.Fatalf("roles %+v", pl.Roles)
		}
		r := pl.Roles[0]
		if tail := r.Args[len(r.Args)-len(p.ExtraArgs):]; !slices.Equal(tail, p.ExtraArgs) {
			t.Errorf("argv ends %q, want the extra_args %q", tail, p.ExtraArgs)
		}
		n := 0
		for _, a := range r.Args {
			if a == "--ctx-checkpoints-device" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("--ctx-checkpoints-device appears %d times in %q", n, r.Args)
		}
		wantRAM, _ := strconv.Atoi(cmp.Or(ram, "0"))
		if r.Needs.DeviceMiB != 6841 || r.Needs.RAMMiB != int64(wantRAM) || pl.ReadyTimeoutS != 435 || pl.API != "chat" {
			t.Errorf("ram option %q: needs %+v, ready_timeout_s %d, api %s", ram, r.Needs, pl.ReadyTimeoutS, pl.API)
		}
		if r.Build != "b1" {
			t.Errorf("build %s, want the pinned b1", r.Build)
		}
	}
}

// The refusals: the script never evicts and never guesses.
func TestSingleRefuses(t *testing.T) {
	p := twinProfile(t)
	cases := []struct {
		name  string
		opts  func(map[string]string)
		facts func([]script.NodeFacts)
		says  string
	}{
		{"node missing", func(o map[string]string) { o["node"] = "node-z" }, nil, `no node "node-z"`},
		{"node held", nil, func(f []script.NodeFacts) { f[0].HeldBy = "other-profile" }, "holds other-profile; not evicting"},
		{"no room for the device need", func(o map[string]string) { o["device_mib"] = "7519" }, nil, "has no room now"},
		{"no room for host RAM", func(o map[string]string) { o["ram_mib"] = "40000" }, nil, "has no room now"},
		{"room only if evicted", nil, func(f []script.NodeFacts) { f[0].FreeDeviceMiB, f[0].FreeDeviceMiBIfEvicted = 100, 7518 }, "has no room now"},
		{"node of another platform", nil, func(f []script.NodeFacts) { f[0].Platform = "linux-arm64-vulkan" }, "has no programs in llama build b1"},
		{"unknown option", func(o map[string]string) { o["tensor_split"] = "1,1" }, nil, "unknown option tensor_split"},
		{"gap in extra args", func(o map[string]string) { delete(o, "extra_arg_3") }, nil, "extra_arg_3 is missing"},
		{"unknown build", func(o map[string]string) { o["build"] = "b2" }, nil, `no build "b2"`},
		{"no device need", func(o map[string]string) { delete(o, "device_mib") }, nil, "option device_mib is required"},
		{"bad timeout", func(o map[string]string) { o["ready_timeout_s"] = "soon" }, nil, "option ready_timeout_s must be a whole number"},
		{"bad number", func(o map[string]string) { o["ctx"] = "64k" }, nil, "option ctx must be a whole number"},
		{"bad boolean", func(o map[string]string) { o["flash_attn"] = "yes" }, nil, "option flash_attn must be true or false"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, facts, _ := singleFleet()
			opts := singleOptions(p, 6841)
			if c.opts != nil {
				c.opts(opts)
			}
			if c.facts != nil {
				c.facts(facts)
			}
			pl, err := runSingle(t, singleScript(t, nil), opts, facts)
			if err == nil {
				t.Fatalf("planned %+v, want a refusal saying %q", pl.Roles, c.says)
			}
			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("refused with %q, want %q", err, c.says)
			}
		})
	}
}
