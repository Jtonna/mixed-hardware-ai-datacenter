package config

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

const goodScript = `
def plan(req, fleet):
    fail("no engine here")
`

func scriptProf(extra string) string {
	src := strings.ReplaceAll(strings.TrimSpace(goodScript), "\n", "\n      ")
	return prof("  s:\n    kind: script\n    script: |\n      " + src + "\n" + extra)
}

func TestScriptProfileParses(t *testing.T) {
	c := mustParse(t, scriptProf("    options:\n      size: 512\n      fast: true\n      name: x\n    ttl: 60s\n"))
	p := c.Profiles["s"]
	if p == nil || p.Kind != core.KindScript || !strings.Contains(p.Script, "def plan") {
		t.Fatalf("profile = %+v", p)
	}
	if p.Options["size"] != "512" || p.Options["fast"] != "true" || p.Options["name"] != "x" {
		t.Fatalf("options = %v", p.Options)
	}
	if p.Engine != "" {
		t.Fatalf("engine = %q, want none (the script names its engines)", p.Engine)
	}
}

func TestScriptProfileRejects(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"no script", prof("  s:\n    kind: script\n"), "script"},
		{"syntax error", prof("  s:\n    kind: script\n    script: \"def plan(req, fleet)\\n  oops(\"\n"), "script"},
		{"no plan function", prof("  s:\n    kind: script\n    script: \"x = 1\\n\"\n"), "plan"},
		{"model", scriptProf("    model: m.gguf\n"), "model"},
		{"ctx", scriptProf("    ctx: 4096\n"), "ctx"},
		{"cmd", scriptProf("    cmd: run\n"), "cmd"},
		{"engine", scriptProf("    engine: llama\n"), "engine"},
		{"force_nodes", scriptProf("    force_nodes: [a]\n"), "force_nodes"},
		{"bad option", scriptProf("    options:\n      x: [1, 2]\n"), "options"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := parseErr(tc.yaml, nil)
			if err == nil || !strings.Contains(err.Error(), `profile "s"`) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error about profile s naming %q, got %v", tc.want, err)
			}
		})
	}
}

func TestImagesRequestTimeoutDefault(t *testing.T) {
	c := mustParse(t, scriptProf(""))
	if got := c.EffectiveImagesRequestTimeout(); got != DefaultImagesRequestTimeout {
		t.Fatalf("unset: %v", got)
	}
	c = mustParse(t, "defaults:\n  images_request_timeout: 90s\n"+scriptProf(""))
	if got := c.EffectiveImagesRequestTimeout().Seconds(); got != 90 {
		t.Fatalf("set: %v", got)
	}
}

// build and files stay refused for every kind until something reads them;
// options are refused for kind llama and kind command and read by kind
// script (req.options).
func TestUnreadEngineFieldsPerKind(t *testing.T) {
	const notYet = "not supported yet (no engine reads it in this release)"
	for _, tc := range []struct{ name, yaml, want string }{
		{"script build", scriptProf("    build: b1\n"), "build: " + notYet},
		{"script files", scriptProf("    files: [a.gguf]\n"), "files: " + notYet},
		{"command options", prof("  c:\n    kind: command\n    cmd: run --port {port}\n    options:\n      threads: 8\n"), "options: " + notYet},
		{"command build", prof("  c:\n    kind: command\n    cmd: run --port {port}\n    build: b1\n"), "build: " + notYet},
	} {
		err := parseErr(tc.yaml, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.want)
		}
	}
	if c := mustParse(t, scriptProf("    options:\n      threads: 8\n")); c.Profiles["s"].Options["threads"] != "8" {
		t.Fatalf("script options = %v", c.Profiles["s"].Options)
	}
}
