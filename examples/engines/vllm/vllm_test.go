package vllm_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

var update = flag.Bool("update", false, "rewrite the golden plans in testdata/")

const (
	profilePath    = "profiles/vllm.star"
	containerPkg   = "packages/container/vllm/v0.36.0"
	programPkg     = "packages/program/vllm/v0.36.0-agentimage"
	containerBuild = "v0.36.0"
	programBuild   = "v0.36.0-agentimage"
	image          = "vllm/vllm-openai@sha256:690e6f539ad5745f0637f6eb0aff180733778e80c3a15fbed66952b131456aa2"
	testNode       = "gpu-node-1" // a generic name: no machine of any fleet
)

// ---- a fake fleet ----

type host struct {
	nodes []script.NodeFacts
	engs  []script.Engine
}

func (h *host) Nodes() []script.NodeFacts { return h.nodes }
func (h *host) Engines() script.Engines   { return h }
func (h *host) Engine(name, build string) (script.Engine, bool) {
	for _, e := range h.engs {
		if e.Name == name && (build == "" || build == e.Build) {
			return e, true
		}
	}
	return script.Engine{}, false
}
func (h *host) FileSizeMiB(string) (int64, bool) { return 0, false }
func (h *host) Probe(context.Context, string, string, string, []string) ([]byte, error) {
	return nil, errors.New("no probes here")
}

func engines() []script.Engine {
	return []script.Engine{
		{Name: "vllm", Build: containerBuild, Runtime: "container", Image: image},
		{Name: "vllm", Build: programBuild, Runtime: "program",
			Platforms: map[string][]string{"linux-amd64-cuda": {"vllm-serve"}}},
	}
}

// node is a discrete-GPU node in no_auto_nodes, as the README asks.
func node() script.NodeFacts {
	return script.NodeFacts{ID: "02:00:00:00:00:01", Name: testNode, Platform: "linux-amd64-cuda", Tier: "4",
		FreeDeviceMiB: 7600, FreeRAMMiB: 20000, FreeDeviceMiBIfEvicted: 7600, FreeRAMMiBIfEvicted: 20000,
		TotalDeviceMiB: 8151, NoAuto: true,
		Capabilities: []string{agentproto.CapGenericLaunch, agentproto.CapContainerLaunch}}
}

func baseOptions() map[string]string {
	return map[string]string{"node": testNode, "device_mib": "4300", "ram_mib": "5000"}
}

func src(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func run(t *testing.T, opts map[string]string, pins map[string]string, nodes []script.NodeFacts) (script.Plan, error) {
	t.Helper()
	return script.Run(context.Background(), src(t),
		script.Request{Profile: "vllm-tinyllama", Model: "vllm-tinyllama", Options: opts, Engines: pins},
		&host{nodes: nodes, engs: engines()}, script.Limits{})
}

// ---- the packages ----

// Both packages pass the engine store's full verification (every file
// hashed, no unlisted file, folder names equal to engine and build).
func TestPackagesImport(t *testing.T) {
	store := enginestore.Open(t.TempDir())
	for _, c := range []struct{ dir, build, runtime string }{
		{containerPkg, containerBuild, "container"},
		{programPkg, programBuild, "program"},
	} {
		ref, err := store.Import(c.dir)
		if err != nil {
			t.Fatalf("%s: %v", c.dir, err)
		}
		p, ok := store.Get(ref)
		if !ok {
			t.Fatalf("%s: imported but not listed", c.dir)
		}
		if ref.Engine != "vllm" || ref.Build != c.build || p.Runtime != c.runtime {
			t.Fatalf("%s: got %s/%s runtime %s", c.dir, ref.Engine, ref.Build, p.Runtime)
		}
	}
}

// The agent image, the container package and the README name one image,
// by digest.
func TestOneImageEverywhere(t *testing.T) {
	digestRE := regexp.MustCompile(`vllm/vllm-openai@sha256:[0-9a-f]{64}`)
	for _, f := range []string{"agent-image/Dockerfile", containerPkg + "/engine.json", "README.md"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range digestRE.FindAllString(string(b), -1) {
			if m != image {
				t.Errorf("%s names %s, want %s", f, m, image)
			}
		}
		if !strings.Contains(string(b), image) {
			t.Errorf("%s does not name %s", f, image)
		}
	}
	df, _ := os.ReadFile("agent-image/Dockerfile")
	if !regexp.MustCompile(`(?m)^FROM ` + regexp.QuoteMeta(image) + `$`).Match(df) {
		t.Error("agent-image/Dockerfile: FROM is not the image by digest")
	}
}

// No private addresses or MACs in this folder, and no node named in the
// script: the node is an option.
func TestNoFleetFacts(t *testing.T) {
	ip := regexp.MustCompile(`\b(10|172|192)\.\d+\.\d+\.\d+\b`)
	mac := regexp.MustCompile(`(?i)\b[0-9a-f]{2}(:[0-9a-f]{2}){5}\b`)
	err := filepath.WalkDir(".", func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if m := ip.Find(b); m != nil {
			t.Errorf("%s: private address %s", p, m)
		}
		for _, m := range mac.FindAll(b, -1) {
			if !bytes.HasPrefix(m, []byte("02:00:00:00:00:")) { // the tests' locally administered ids
				t.Errorf("%s: MAC %s", p, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The script names no node of its own: the node is the node option.
	if m := regexp.MustCompile(`fleet\.node\(\s*"`).FindString(src(t)); m != "" {
		t.Errorf("%s names a node literally (%s); take it from the node option", profilePath, m)
	}
}

// ---- the plans ----

func golden(t *testing.T, name string, pl script.Plan) {
	t.Helper()
	got, err := json.MarshalIndent(pl, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs:\n%s", path, got)
	}
}

func TestPlanContainerGolden(t *testing.T) {
	opts := baseOptions()
	opts["shm_mib"] = "1024"
	pl, err := run(t, opts, map[string]string{"vllm": containerBuild}, []script.NodeFacts{node()})
	if err != nil {
		t.Fatal(err)
	}
	r := pl.Roles[0]
	if r.Runtime != "container" || r.Image != image || r.Program != "" || r.ShmMiB != 1024 {
		t.Fatalf("role %+v", r)
	}
	golden(t, "plan-container.json", pl)
}

func TestPlanProgramGolden(t *testing.T) {
	opts := baseOptions()
	opts["cache_dir"] = "/var/lib/potluck-agent/vllm"
	pl, err := run(t, opts, map[string]string{"vllm": programBuild}, []script.NodeFacts{node()})
	if err != nil {
		t.Fatal(err)
	}
	r := pl.Roles[0]
	if r.Runtime != "program" || r.Program != "vllm-serve" || r.Image != "" || r.Args[0] != "--host" || r.Args[1] != "{bind}" {
		t.Fatalf("role %+v", r)
	}
	if r.Env["HF_HOME"] != "/var/lib/potluck-agent/vllm/hf" || r.Env["VLLM_CACHE_ROOT"] != "/var/lib/potluck-agent/vllm/vllm" {
		t.Fatalf("env %v", r.Env)
	}
	golden(t, "plan-program.json", pl)
}

// Both packages ask vLLM for a stream's usage (include_usage), and only that,
// and read it in the OpenAI places (usage = {}): the request log needs the
// counts and the cached tokens, and Potluck derives both rates.
func TestPlanAsksForStreamUsage(t *testing.T) {
	for _, build := range []string{containerBuild, programBuild} {
		pl, err := run(t, baseOptions(), map[string]string{"vllm": build}, []script.NodeFacts{node()})
		if err != nil {
			t.Fatal(err)
		}
		if pl.RequestDefaults == nil {
			t.Fatalf("%s: no request_defaults", build)
		}
		if got := pl.RequestDefaults.Map(); len(got) != 1 || !got["/stream_options/include_usage"] {
			t.Fatalf("%s: request_defaults %v, want only /stream_options/include_usage", build, got)
		}
		if pl.Usage == nil {
			t.Fatalf("%s: no usage mapping (usage = {} for the OpenAI places)", build)
		}
		if got := pl.Usage.Map()["tokens_reused"]; len(got) == 0 || got[0] != "/usage/prompt_tokens_details/cached_tokens" {
			t.Fatalf("%s: tokens_reused read from %v, want /usage/prompt_tokens_details/cached_tokens first", build, got)
		}
	}
}

// The key never reaches a command line; the GPU is never fully claimed by
// default; the defaults are the documented ones.
func TestPlanDefaults(t *testing.T) {
	for _, build := range []string{containerBuild, programBuild} {
		pl, err := run(t, baseOptions(), map[string]string{"vllm": build}, []script.NodeFacts{node()})
		if err != nil {
			t.Fatal(err)
		}
		r := pl.Roles[0]
		args := strings.Join(r.Args, " ")
		for _, want := range []string{"--model TinyLlama/TinyLlama-1.1B-Chat-v1.0", "--gpu-memory-utilization 0.5",
			"--max-model-len 2048", "--enforce-eager", "--enable-prompt-tokens-details", "--port {port}", "--served-model-name vllm-tinyllama"} {
			if !strings.Contains(args, want) {
				t.Errorf("%s: args %q lack %q", build, args, want)
			}
		}
		if strings.Contains(args, "{key}") || r.Env["VLLM_API_KEY"] != "{key}" {
			t.Errorf("%s: key in args or not in env: %q %v", build, args, r.Env)
		}
		if r.Needs.DeviceMiB != 4300 || r.Needs.RAMMiB != 5000 || pl.ReadyTimeoutS != 600 || pl.API != "chat" || pl.Health != "/health" {
			t.Errorf("%s: plan %+v", build, pl)
		}
	}
}

func TestModelFromTheModelsFolder(t *testing.T) {
	opts := baseOptions()
	opts["model"] = "models:hf/tiny-chat"
	pl, err := run(t, opts, map[string]string{"vllm": containerBuild}, []script.NodeFacts{node()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(pl.Roles[0].Args, " "), "--model {models}/hf/tiny-chat") {
		t.Fatalf("args %v", pl.Roles[0].Args)
	}
}

func TestRefusals(t *testing.T) {
	pinC := map[string]string{"vllm": containerBuild}
	pinP := map[string]string{"vllm": programBuild}
	held := node()
	held.HeldBy = "other-profile"
	noCtr := node()
	noCtr.Capabilities = []string{agentproto.CapGenericLaunch}
	with := func(k, v string) map[string]string {
		o := baseOptions()
		if v == "" {
			delete(o, k)
		} else {
			o[k] = v
		}
		return o
	}
	for _, c := range []struct {
		name  string
		opts  map[string]string
		pins  map[string]string
		nodes []script.NodeFacts
		says  string
	}{
		{"no pin", baseOptions(), nil, []script.NodeFacts{node()}, "pin the vllm build"},
		{"unknown option", with("gpu_utilisation", "0.5"), pinC, []script.NodeFacts{node()}, `unknown option "gpu_utilisation"`},
		{"no node option", with("node", ""), pinC, []script.NodeFacts{node()}, "option node is required"},
		{"unknown node", with("node", "gpu-node-9"), pinC, []script.NodeFacts{node()}, "gpu-node-9"},
		{"held node", baseOptions(), pinC, []script.NodeFacts{held}, "holds other-profile; this profile never evicts"},
		{"no device_mib", with("device_mib", ""), pinC, []script.NodeFacts{node()}, "option device_mib is required"},
		{"no ram_mib", with("ram_mib", ""), pinC, []script.NodeFacts{node()}, "option ram_mib is required"},
		{"device_mib not a number", with("device_mib", "4G"), pinC, []script.NodeFacts{node()}, "must be a whole number"},
		{"gpu_util 1", with("gpu_util", "1"), pinC, []script.NodeFacts{node()}, "fraction above 0 and below 1"},
		{"gpu_util 1.0", with("gpu_util", "1.0"), pinC, []script.NodeFacts{node()}, "fraction above 0 and below 1"},
		{"gpu_util 0.0", with("gpu_util", "0.0"), pinC, []script.NodeFacts{node()}, "fraction above 0 and below 1"},
		{"gpu_util text", with("gpu_util", "half"), pinC, []script.NodeFacts{node()}, "fraction above 0 and below 1"},
		{"container without container_launch", baseOptions(), pinC, []script.NodeFacts{noCtr}, "cannot launch containers"},
		{"cache_dir on a container", with("cache_dir", "/var/cache/x"), pinC, []script.NodeFacts{node()}, "cache_dir is for the program package"},
		{"shm_mib on a program", with("shm_mib", "1024"), pinP, []script.NodeFacts{node()}, "shm_mib is for the container package"},
		{"relative cache_dir", with("cache_dir", "cache"), pinP, []script.NodeFacts{node()}, "must be an absolute path"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := run(t, c.opts, c.pins, c.nodes)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v, want a refusal saying %q", err, c.says)
			}
		})
	}
}

// A program package needs no container_launch: the program runs in the
// agent's own container.
func TestProgramNeedsNoContainerLaunch(t *testing.T) {
	n := node()
	n.Capabilities = []string{agentproto.CapGenericLaunch}
	if _, err := run(t, baseOptions(), map[string]string{"vllm": programBuild}, []script.NodeFacts{n}); err != nil {
		t.Fatal(err)
	}
}
