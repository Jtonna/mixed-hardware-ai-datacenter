package agentdeploy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// potluck-agent-downgrade, run under sh with a fake systemctl first on PATH
// (the real tools behind it) and the test hook POTLUCK_DOWNGRADE_TEST=1 (no
// root check). The binaries are small scripts that print their release.

type dgEnv struct {
	t                                 *testing.T
	sh, bin, fake, dir                string
	installed, state, unitFile, older string
	out                               string
	code                              int
}

func newDg(t *testing.T) *dgEnv {
	sh := findSh()
	if sh == "" {
		t.Skip("no POSIX sh on this machine")
	}
	dir := t.TempDir()
	e := &dgEnv{t: t, sh: sh, dir: dir, bin: filepath.Join(dir, "bin"), fake: filepath.Join(dir, "fake")}
	os.MkdirAll(e.bin, 0o755)
	os.MkdirAll(e.fake, 0o755)
	os.WriteFile(filepath.Join(e.bin, "systemctl"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/systemctl.log"
case "$1" in
	show) if [ -f "$FAKE_DIR/transient" ]; then echo Transient=yes; else echo Transient=no; fi ;;
	list-units) [ -f "$FAKE_DIR/launch" ] && echo "potluck-launch-ln-1.service loaded active running" ;;
	is-active) echo active ;;
esac
exit 0
`), 0o755)
	e.installed = filepath.Join(dir, "usr", "local", "bin", "potluck-agent")
	e.state = filepath.Join(dir, "run", "potluck")
	e.unitFile = filepath.Join(dir, "etc", "potluck-agent.service")
	e.older = filepath.Join(dir, "potluck-agent-0.1.12")
	for _, d := range []string{filepath.Dir(e.installed), e.state, filepath.Dir(e.unitFile)} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(e.installed, []byte("#!/bin/sh\necho 0.1.13\n"), 0o755)
	os.WriteFile(e.installed+".update-attempt", []byte("0.1.13 abcd\n"), 0o644)
	os.WriteFile(filepath.Join(e.state, "update-attempt"), []byte("0.1.13 abcd\n"), 0o644)
	os.WriteFile(e.unitFile, []byte("[Service]\nExecStart=/usr/local/bin/potluck-agent --potluck 192.0.2.10:3123 --model-source dir:/models --install bare\n"), 0o644)
	os.WriteFile(e.older, []byte("#!/bin/sh\necho 0.1.12\n"), 0o755)
	return e
}

func (e *dgEnv) run(extra ...string) {
	e.t.Helper()
	abs, _ := filepath.Abs("potluck-agent-downgrade")
	args := append([]string{"--binary", shPath(e.older), "--release", "0.1.12", "--bin", shPath(e.installed),
		"--state-dir", shPath(e.state), "--unit-file", shPath(e.unitFile)}, extra...)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.sh, append([]string{"-c", `PATH="$FAKE_BIN:$PATH"; exec sh "$0" "$@"`, shPath(abs)}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "DRY_RUN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "FAKE_BIN="+shPath(e.bin), "FAKE_DIR="+shPath(e.fake), "POTLUCK_DOWNGRADE_TEST=1")
	out, err := cmd.CombinedOutput()
	e.out, e.code = string(out), 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatal(err)
		}
		e.code = ee.ExitCode()
	}
}

func (e *dgEnv) snapshot() map[string]string {
	m := map[string]string{}
	filepath.Walk(e.dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || strings.HasPrefix(p, e.fake) {
			return nil
		}
		b, _ := os.ReadFile(p)
		m[p] = string(b)
		return nil
	})
	return m
}

func (e *dgEnv) changing() []string {
	var out []string
	for _, l := range e.log() {
		if !strings.HasPrefix(l, "show ") && !strings.HasPrefix(l, "list-units ") && !strings.HasPrefix(l, "is-active ") {
			out = append(out, l)
		}
	}
	return out
}

func (e *dgEnv) log() []string {
	b, _ := os.ReadFile(filepath.Join(e.fake, "systemctl.log"))
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestDowngradeDryRunChangesNothing(t *testing.T) {
	e := newDg(t)
	before := e.snapshot()
	e.run("--dry-run", "--set-potluck", "192.0.2.10:3122")
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.out)
	}
	after := e.snapshot()
	if len(after) != len(before) {
		t.Fatalf("files changed: %v -> %v", before, after)
	}
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed", p)
		}
	}
	if c := e.changing(); len(c) != 0 {
		t.Fatalf("dry run called systemctl %v", c)
	}
	for _, want := range []string{"would run: systemctl stop potluck-agent.service", "would run: mv -f", "would run: rm -f",
		"would run: sed -i s#--potluck [^ ]*#--potluck 192.0.2.10:3122#", "would run: systemctl start potluck-agent.service", "nothing was changed",
		"installed " + shPath(e.installed) + ": release 0.1.13", "--potluck 192.0.2.10:3123, after: --potluck 192.0.2.10:3122"} {
		if !strings.Contains(e.out, want) {
			t.Errorf("output lacks %q:\n%s", want, e.out)
		}
	}
}

func TestDowngradeInstallsTheOlderAgent(t *testing.T) {
	e := newDg(t)
	e.run("--set-potluck", "192.0.2.10:3122")
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.out)
	}
	b, _ := os.ReadFile(e.installed)
	if !strings.Contains(string(b), "0.1.12") {
		t.Fatalf("installed: %s", b)
	}
	if b, _ := os.ReadFile(e.installed + ".pre-downgrade"); !strings.Contains(string(b), "0.1.13") {
		t.Fatalf("pre-downgrade: %s", b)
	}
	for _, p := range []string{filepath.Join(e.state, "update-attempt"), e.installed + ".update-attempt"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still there", p)
		}
	}
	u, _ := os.ReadFile(e.unitFile)
	if !strings.Contains(string(u), "--potluck 192.0.2.10:3122 --model-source") {
		t.Fatalf("unit: %s", u)
	}
	got := strings.Join(e.changing(), "|")
	if got != "stop potluck-agent.service|daemon-reload|start potluck-agent.service" {
		t.Fatalf("systemctl calls %q", got)
	}
	if !strings.Contains(e.out, "is release 0.1.12") {
		t.Fatal(e.out)
	}
}

func TestDowngradeRefusals(t *testing.T) {
	cases := []struct {
		name, file string
		args       []string
		want       string
	}{
		{"launch running", "launch", nil, "a launch runs"},
		{"transient unit", "transient", nil, "transient unit (RAM-only node)"},
		// A RAM-only node has no installed agent: the transient-unit message
		// comes first, not "no installed agent".
		{"transient unit, no installed agent", "transient", nil, "transient unit (RAM-only node)"},
		{"wrong release", "", []string{"--release", "0.1.11"}, "reports release '0.1.12', not 0.1.11"},
		{"wrong sha", "", []string{"--sha256", strings.Repeat("0", 64)}, "sha256 is"},
		{"bad potluck", "", []string{"--set-potluck", "live:3122"}, "wants <ipv4>:<port>"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newDg(t)
			if c.file != "" {
				os.WriteFile(filepath.Join(e.fake, c.file), nil, 0o644)
			}
			if strings.Contains(c.name, "no installed agent") {
				os.Remove(e.installed)
			}
			before := e.snapshot()
			e.run(c.args...)
			if e.code == 0 || !strings.Contains(e.out, c.want) {
				t.Fatalf("exit %d, want %q\n%s", e.code, c.want, e.out)
			}
			after := e.snapshot()
			for p, b := range before {
				if after[p] != b {
					t.Errorf("%s changed", p)
				}
			}
			if c := e.changing(); len(c) != 0 {
				t.Fatalf("systemctl %v", c)
			}
		})
	}
}
