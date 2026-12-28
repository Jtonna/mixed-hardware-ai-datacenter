package llama_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/agentrender"
)

// Speculative decoding (a draft model, or the model's own multi-token
// prediction head, "MTP") has no profile field: a kind: llama profile turns
// it on only through extra_args (--spec-type, --spec-draft-n-max, -ctkd,
// -ctvd, -md, ...). The Go path has no draft-specific launch logic, so the
// proof that the library renders these profiles like Go is that their
// extra_args reach every command line byte for byte and in order, and that
// no flag the launch manages collides with them. The differential tests
// (lib_diff_test.go, plan_diff_test.go, single_test.go) compare the
// library with Go on these profiles like on every other; the tests here
// check the rule itself on both paths, against tails written out by hand.

// draftCase is one fixture profile with draft settings.
type draftCase struct {
	// tail is the end of every host command line: the profile's
	// extra_args without --ctx-checkpoints and --cache-ram (any spelling)
	// and their values, which the launch reads and passes in place of the
	// cluster value, earlier on the line.
	tail []string
	// projected is the end of the projection's command line (before
	// --fit-print json): tail without the server-only flags. nil: the
	// profile has no projection, refused with refusedBy.
	projected []string
	refusedBy string
}

// mtpArgs is the extra_args shape of the production MTP profiles.
var mtpArgs = []string{"--chat-template-kwargs", `{"enable_thinking":false}`, "--spec-type", "ngram-mod,draft-mtp",
	"--spec-draft-n-max", "1", "-ctkd", "q8_0", "-ctvd", "q8_0", "--spec-ngram-mod-n-max", "16", "--spec-ngram-mod-n-min", "8"}

// mtpProjected is mtpArgs as the projection gets them.
var mtpProjected = mtpArgs[2:]

// draftCases are testdata/profiles.json's draft profiles.
var draftCases = map[string]draftCase{
	"mtp-auto":           {tail: mtpArgs, projected: mtpProjected},
	"mtp-single-node":    {tail: mtpArgs, projected: mtpProjected},
	"mtp-split-3":        {tail: mtpArgs, projected: mtpProjected},
	"mtp-scheduler-host": {tail: mtpArgs, projected: mtpProjected},
	"mtp-thinking": {
		tail:      []string{"--chat-template-kwargs", `{"reasoning_effort":"high"}`, "--spec-type", "draft-mtp", "--spec-draft-n-max", "1", "-ctkd", "q8_0", "-ctvd", "q8_0"},
		projected: []string{"--spec-type", "draft-mtp", "--spec-draft-n-max", "1", "-ctkd", "q8_0", "-ctvd", "q8_0"},
	},
	"mtp-host-memory": {
		tail:      []string{"--spec-type", "draft-mtp", "--spec-draft-n-max", "2", "-ctkd", "q8_0", "--checkpoint-near-min-step", "16", "-ctvd", "q8_0"},
		projected: []string{"--spec-type", "draft-mtp", "--spec-draft-n-max", "2", "-ctkd", "q8_0", "-ctvd", "q8_0"},
	},
	"mtp-underscores": {
		tail:      []string{"--spec_type", "draft-mtp", "--spec_draft_n_max", "3", "--cache_type_k_draft", "q8_0", "--cache_type_v_draft", "q8_0"},
		projected: []string{"--spec_type", "draft-mtp", "--spec_draft_n_max", "3", "--cache_type_k_draft", "q8_0", "--cache_type_v_draft", "q8_0"},
	},
	"draft-model-single-node": {
		tail:      []string{"-md", "draft.gguf", "-ngld", "99", "-cd", "8192", "-devd", "CUDA0", "-ctkd", "q8_0", "-ctvd", "q8_0", "--spec-draft-n-max", "16", "--spec-draft-n-min", "1"},
		refusedBy: "-md",
	},
	"draft-model-split-3": {
		tail:      []string{"--spec-draft-model", "draft.gguf", "--spec-draft-ngl", "999", "--spec-draft-device", "RPC0", "--spec-draft-n-max", "8"},
		refusedBy: "--spec-draft-model",
	},
	"draft-model-hf": {
		tail:      []string{"-hfd", "example-org/draft-GGUF", "--spec-draft-n-max", "4"},
		refusedBy: "-hfd",
	},
}

// isDraft reports whether c is one of draftCases.
func isDraft(c profileCase) bool {
	_, ok := draftCases[c.name]
	return ok && c.input == "llama-fixture"
}

// draftProfileCases are the draft cases of profileCases, every fixture
// profile and variant present.
func draftProfileCases(t *testing.T) []profileCase {
	t.Helper()
	cases, _ := profileCases(t)
	var out []profileCase
	seen := map[string]int{}
	for _, c := range cases {
		if isDraft(c) {
			out = append(out, c)
			seen[c.name]++
		}
	}
	for name := range draftCases {
		if seen[name] != len(variants) {
			t.Fatalf("draft profile %s: %d cases, want one per settings variant (%d)", name, seen[name], len(variants))
		}
	}
	return out
}

// managedOnce are the flags the launch sets itself: each must appear once
// on a host command line, so no draft flag was read as one of them.
var managedOnce = []string{"--port", "-m", "-c", "--parallel", "--api-key-file", "--n-gpu-layers", "--fit", "--jinja",
	"--cache-ram", "--ctx-checkpoints", "-lv"}

// checkLine checks one command line of c: it ends with want, byte for byte;
// each flag of want appears on it as often as in want (nothing dropped,
// nothing added by the launch); the managed flags appear once; and the KV
// cache type flags of the profile (-ctk, -ctv) appear once with its value,
// beside the draft's own -ctkd and -ctvd.
func checkLine(t *testing.T, where string, c profileCase, line, want []string, managed []string) {
	t.Helper()
	if len(line) < len(want) || !slices.Equal(line[len(line)-len(want):], want) {
		t.Errorf("%s: the line does not end with the extra_args\n line %q\n want ...%q", where, line, want)
		return
	}
	for _, a := range want {
		if strings.HasPrefix(a, "-") && count(line, a) != count(want, a) {
			t.Errorf("%s: %s appears %d times on the line, %d times in the extra_args", where, a, count(line, a), count(want, a))
		}
	}
	for _, m := range managed {
		if n := count(line, m); n != 1 {
			t.Errorf("%s: managed flag %s appears %d times in %q", where, m, n, line)
		}
	}
	kv := c.p.KVQuant
	for _, f := range []string{"-ctk", "-ctv"} {
		i := slices.Index(line, f)
		switch {
		case kv == "" || kv == "f16":
			if i >= 0 {
				t.Errorf("%s: %s without a kv_quant", where, f)
			}
		case count(line, f) != 1 || i+1 >= len(line) || line[i+1] != kv:
			t.Errorf("%s: want one %s %s in %q", where, f, kv, line)
		}
	}
}

func count(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// The engine's part of a host launch on a node, and the command line on
// the scheduler's own machine, on the Go path and the library's.
func TestDraftArgsPassThroughLaunchArgs(t *testing.T) {
	g, th := loadLib(t)
	n := 0
	for _, c := range draftProfileCases(t) {
		want := draftCases[c.name].tail
		e := engine.For(c.p)
		prof, cl := profDict(c.p), clDict(c.cfg)
		host := engine.HostLaunchArgs(e, c.p, instance.HostOptionsFromConfig(c.cfg))
		lib := toStrings(t, call(t, g, th, "host_launch_args", prof, cl))
		hostManaged := []string{"--n-gpu-layers", "--fit", "--jinja", "--cache-ram", "--ctx-checkpoints", "-lv"}
		checkLine(t, c.String()+" | go host_launch_args", c, host, want, hostManaged)
		checkLine(t, c.String()+" | library host_launch_args", c, lib, want, hostManaged)
		n += 2
		for _, pc := range placements() {
			if pc.Name != "1-local" && pc.Name != "4-local-3rpc" && pc.Name != "2-local-remote" {
				continue
			}
			argv, err := e.LaunchArgs(c.p, pc.Placement, 41000, instance.OptionsFromConfig(c.cfg))
			r := tuple(call(t, g, th, "build_args", prof, plDict(pc.Placement), 41000, cl))
			if err != nil || r[1] != "" {
				if c.name == "draft-model-split-3" { // tensor_split [2, 1, 1] needs three nodes
					continue
				}
				t.Fatalf("%s | %s: go %v, library %v", c, pc.Name, err, r[1])
			}
			schedManaged := []string{"--model", "--ctx-size", "--parallel", "--device", "--n-gpu-layers", "--fit", "--jinja", "--cache-ram", "--ctx-checkpoints", "-lv"}
			checkLine(t, c.String()+" | "+pc.Name+" | go build_args", c, argv, want, schedManaged)
			checkLine(t, c.String()+" | "+pc.Name+" | library build_args", c, toStrings(t, r[0]), want, schedManaged)
			n += 2
		}
	}
	// two lines per case, two more per scheduler placement (one of three
	// for the profile whose tensor_split needs three nodes)
	if least := (8*(len(draftCases)-1) + 4) * len(variants); n < least {
		t.Fatalf("%d command lines checked, want at least %d", n, least)
	}
}

// The memory projection: an MTP profile is projected with its draft
// settings (only the server-only flags removed), a profile with a separate
// draft model is refused on both paths with the same message.
func TestDraftProjection(t *testing.T) {
	g, th := loadLib(t)
	n := 0
	for _, c := range draftProfileCases(t) {
		dc := draftCases[c.name]
		e := engine.For(c.p)
		prof, cl := profDict(c.p), clDict(c.cfg)
		bin := c.cfg.Defaults.FitParamsBin
		for _, pc := range placements() {
			if pc.Name != "1-remote" && pc.Name != "3-remote-explicit" && pc.Name != "4-host-node-rpc" {
				continue
			}
			if c.name == "draft-model-split-3" && len(pc.Placement.Nodes) == 4 {
				continue // its tensor_split needs three nodes (or one)
			}
			where := fmt.Sprintf("%s | %s", c, pc.Name)
			argv, _, _, err := engine.ProjectArgsHosted(e, c.p, pc.Placement, 0, false, false, instance.OptionsFromConfig(c.cfg), bin)
			r := tuple(call(t, g, th, "project_args_hosted", prof, plDict(pc.Placement), 0, false, false, cl, bin))
			n++
			if dc.projected == nil {
				msg := fmt.Sprintf("instance: extra_args load a second model file (%s); the projection covers the model file alone", dc.refusedBy)
				if err == nil || err.Error() != msg || r[3] != msg {
					t.Errorf("%s: go %v, library %q, want both refused with %q", where, err, r[3], msg)
				}
				continue
			}
			if err != nil || r[3] != "" {
				t.Fatalf("%s: go %v, library %v", where, err, r[3])
			}
			want := append(append([]string{}, dc.projected...), "--fit-print", "json")
			checkLine(t, where+" | go projection", c, argv, want, []string{"--model", "--ctx-size", "--fit"})
			checkLine(t, where+" | library projection", c, toStrings(t, r[0]), want, []string{"--model", "--ctx-size", "--fit"})
		}
	}
	if least := (3*len(draftCases) - 1) * len(variants); n < least {
		t.Fatalf("%d projections checked, want at least %d", n, least)
	}
}

// What each node would start, through the real agent launch manager: the
// host's argv ends with the extra_args on both paths, on one node, split
// over three nodes and hosted beside three workers; the workers get none
// of them.
func TestDraftArgsPassThroughAgentLaunch(t *testing.T) {
	eng := llamaEngine(t)
	root := agentrender.NewRoot(t.TempDir(), "llama-server", "rpc-server")
	n := 0
	for _, c := range draftProfileCases(t) {
		want := draftCases[c.name].tail
		for _, pc := range hostedPlacements() {
			if pc.Name != "1-remote" && pc.Name != "3-remote-explicit" && pc.Name != "4-host-node-rpc" {
				continue
			}
			pl := pc.Placement
			if c.name == "draft-model-split-3" && len(pl.Nodes) != 3 {
				continue // its tensor_split needs three nodes
			}
			an, facts := fleetOf(pl, false)
			pl.Nodes = append([]core.PlacedNode(nil), pl.Nodes...)
			addrOf := map[string]string{}
			for i, nd := range pl.Nodes {
				pl.Nodes[i].Addr = fmt.Sprintf("%s:%d", an[i].Bind, agentrender.Port)
				addrOf[string(nd.ID)] = pl.Nodes[i].Addr
				if err := root.ModelFile(an[i].ID, c.p.Model); err != nil {
					t.Fatal(err)
				}
			}
			where := fmt.Sprintf("%s | %s", c, pc.Name)
			hreq, wreqs := goHostRequests(c.p, pl, c.cfg, intp(40))
			reqs, err := scriptRequests(hostedScript(c.p, c.cfg, pl, intp(40)), script.Request{Profile: "p", Model: "p"}, &scriptHost{nodes: facts, eng: eng}, addrOf)
			if err != nil {
				t.Fatalf("%s: script: %v", where, err)
			}
			for i, a := range an {
				goReq := hreq
				if i > 0 {
					goReq = wreqs[i-1]
				}
				gst, gref := root.Launch(a, goReq)
				sst, sref := root.Launch(a, reqs[a.ID])
				if gref != "" || sref != "" {
					t.Fatalf("%s on %s: refused: go %q, script %q", where, a.ID, gref, sref)
				}
				if i == 0 {
					checkLine(t, where+" | go host", c, gst.Args, want, managedOnce)
					checkLine(t, where+" | script host", c, sst.Args, want, managedOnce)
					n += 2
					continue
				}
				for _, line := range [][]string{gst.Args, sst.Args} {
					for _, a := range want {
						if strings.HasPrefix(a, "-") && slices.Contains(line, a) {
							t.Errorf("%s: worker %s got %s: %q", where, an[i].ID, a, line)
						}
					}
				}
			}
		}
	}
	if least := 2 * (3*(len(draftCases)-1) + 1) * len(variants); n < least {
		t.Fatalf("%d host launches checked, want at least %d", n, least)
	}
}

func toStrings(t *testing.T, v any) []string {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("not a list: %#v", v)
	}
	out := make([]string, len(l))
	for i, e := range l {
		out[i] = e.(string)
	}
	return out
}

// requireDraftCompared fails unless every draft profile of draftCases was
// compared (or started alike) at least least times by a differential test:
// n counts per profile; least is what the committed fixtures give.
func requireDraftCompared(t *testing.T, n map[string]int, least int) {
	t.Helper()
	for name := range draftCases {
		if n[name] < least {
			t.Errorf("draft profile %s: %d comparisons, want at least %d: the test's input shrank", name, n[name], least)
		}
	}
	t.Logf("draft profiles compared: %v", n)
}
