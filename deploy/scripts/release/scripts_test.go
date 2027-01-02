// Package releasescripts holds only the test harness of the release scripts
// switch.sh and docker-agent-update.sh.
//
// The harness runs the real scripts under bash (Git Bash on Windows) with
// fake docker, curl, jq, ssh and scp first on PATH. The fake ssh runs the
// remote command under sh with HOME set to a fake node's home folder, so the
// commands the scripts send to a node really run, against fake docker. Every
// fake logs its arguments. The tests prove two things for each script: the
// dry run (--dry-run and DRY_RUN=1) changes nothing (the folders the script
// works on are byte for byte the same afterwards, no fake logged a command
// that changes state, nothing was copied to the node), and the real run does
// change what it should (a control: the harness would see a change).
package releasescripts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

func findBash() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

// shPath turns a path into the form bash understands ("/c/Users/..." for
// Git Bash, where ':' would split PATH).
func shPath(p string) string {
	p = filepath.ToSlash(p)
	if runtime.GOOS == "windows" && len(p) >= 2 && p[1] == ':' {
		p = "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

var fakes = map[string]string{
	// docker on the scheduler machine and on the node: logs, answers reads.
	"docker": `printf '%s\n' "$*" >> "$FAKE_DIR/docker.log"
case "$1" in
	top) echo "PID COMMAND"; echo "1 docker-init"; echo "7 potluck-agent"
		[ -f "$FAKE_DIR/extra-proc" ] && echo "9 llama-server"
		exit 0 ;;
	inspect)
		case "$*" in
			*Config.Image*) echo potluck-agent:0.1.12 ;;
			*Args*) echo '["--potluck","192.0.2.1:3122"]' ;;
		esac
		exit 0 ;;
	image) echo "image ok sha256:0000"; exit 0 ;;
	run) case "$*" in *version*) echo 0.1.13 ;; esac; exit 0 ;;
esac
exit 0
`,
	"curl": `printf '%s\n' "$*" >> "$FAKE_DIR/curl.log"
case "$*" in
	*/api/status*) if [ -f "$FAKE_DIR/loaded" ]; then echo '{"instances":[{"profile":"p"}],"queue":[]}'; else echo '{"instances":[],"queue":[]}'; fi ;;
	*/api/system*) echo '{"version":"v","programs":{}}' ;;
esac
exit 0
`,
	// jq: only the filters switch.sh uses.
	"jq": `printf '%s\n' "$*" >> "$FAKE_DIR/jq.log"
case "$*" in
	"-r .release "*) sed -n 's/.*"release": *"\([^"]*\)".*/\1/p' "$3" ;;
	*instances*length*) if [ -f "$FAKE_DIR/loaded" ]; then echo 1; else echo 0; fi ;;
	*queue*length*) echo 0 ;;
	*) cat ;;
esac
`,
	"ssh": `for last; do :; done
printf '%s\n' "$last" >> "$FAKE_DIR/ssh.log"
HOME=$FAKE_NODE ${FAKE_SH:-sh} -c "$last"
`,
	"scp": `printf '%s\n' "$*" >> "$FAKE_DIR/scp.log"
for a; do case $a in -*|BatchMode=yes) ;; *:*) dst=${a#*:} ;; *) src=$a ;; esac; done
cp "$src" "$FAKE_NODE/$dst"
`,
}

type env struct {
	t                     *testing.T
	bash, bin, fake, node string
	dir                   string // the scripts' working folder ("" : the test's)
	out                   string
	code                  int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	b := findBash()
	if b == "" {
		t.Skip("no bash on this machine")
	}
	dir := t.TempDir()
	e := &env{t: t, bash: b, bin: filepath.Join(dir, "bin"), fake: filepath.Join(dir, "fake"), node: filepath.Join(dir, "node")}
	for _, p := range []string{e.bin, e.fake, e.node} {
		os.MkdirAll(p, 0o755)
	}
	for name, body := range fakes {
		os.WriteFile(filepath.Join(e.bin, name), []byte("#!/bin/sh\n"+body), 0o755)
	}
	return e
}

// run runs script with args; extra are "K=V" settings.
func (e *env) run(script string, extra []string, args ...string) {
	e.t.Helper()
	abs, _ := filepath.Abs(script)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// PATH is prepended inside bash: Git Bash converts a Windows PATH it is
	// started with, not a mixed one.
	cmd := exec.CommandContext(ctx, e.bash, append([]string{"-c", `PATH="$FAKE_BIN:$PATH"; exec bash "$0" "$@"`, shPath(abs)}, args...)...)
	for _, kv := range os.Environ() {
		k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if k != "DRY_RUN" && k != "FROM_REL" && k != "POTLUCK_ROOT" && k != "LIVE" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "FAKE_BIN="+shPath(e.bin), "FAKE_DIR="+shPath(e.fake), "FAKE_NODE="+shPath(e.node))
	cmd.Env = append(cmd.Env, extra...)
	cmd.Dir = e.dir
	out, err := cmd.CombinedOutput()
	e.out = string(out)
	e.code = 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			e.t.Fatalf("%s: %v\n%s", script, err, e.out)
		}
		e.code = ee.ExitCode()
	}
}

func (e *env) log(name string) []string {
	b, _ := os.ReadFile(filepath.Join(e.fake, name))
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// tree is every file and folder under root with the sha256 of each file.
func tree(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			lines = append(lines, "d "+filepath.ToSlash(rel))
			return nil
		}
		b, _ := os.ReadFile(p)
		h := sha256.Sum256(b)
		lines = append(lines, "f "+filepath.ToSlash(rel)+" "+hex.EncodeToString(h[:]))
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func write(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// readOnlyDocker are the docker sub-commands that change nothing.
func readOnlyDocker(line string) bool {
	for _, p := range []string{"image inspect ", "inspect ", "top ", "ps "} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

func checkDockerReadOnly(t *testing.T, e *env) {
	t.Helper()
	for _, l := range e.log("docker.log") {
		if !readOnlyDocker(l) {
			t.Errorf("dry run ran docker %s", l)
		}
	}
}

// ---------------------------------------------------------------- switch.sh

type switchFix struct {
	root, staged string
}

func newSwitch(t *testing.T, e *env) switchFix {
	dir := t.TempDir()
	f := switchFix{root: filepath.Join(dir, "srv"), staged: filepath.Join(dir, "out", "programs", "0.1.13")}
	write(t, filepath.Join(f.root, "compose", "docker-compose.override.yml"), "services:\n  potluck:\n    image: llm-scheduler:old\n", 0o644)
	write(t, filepath.Join(f.root, "programs", "0.1.12", "release.json"), `{"release": "0.1.12", "builds": {"llama": "bec9b8e0e"}}`+"\n", 0o644)
	write(t, filepath.Join(f.root, "data", "potluck.db"), "db\n", 0o644)
	write(t, filepath.Join(f.staged, "release.json"), `{"release": "0.1.13", "builds": {"llama": "bec9b8e0e"}}`+"\n", 0o644)
	write(t, filepath.Join(f.staged, "agent", "potluck-agent-linux-amd64"), "agent\n", 0o755)
	h := sha256.Sum256([]byte("agent\n"))
	write(t, filepath.Join(f.staged, "agent", "SHA256SUMS"), hex.EncodeToString(h[:])+"  potluck-agent-linux-amd64\n", 0o644)
	return f
}

func (f switchFix) args() []string {
	return []string{"llm-scheduler:old", "llm-scheduler:new", shPath(f.staged), "v117"}
}

func TestSwitchDryRunChangesNothing(t *testing.T) {
	for _, mode := range []string{"flag", "env"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			f := newSwitch(t, e)
			before, beforeStaged := tree(t, f.root), tree(t, f.staged)
			extra := []string{"POTLUCK_ROOT=" + shPath(f.root)}
			args := f.args()
			if mode == "flag" {
				args = append([]string{"--dry-run"}, args...)
			} else {
				extra = append(extra, "DRY_RUN=1")
			}
			e.run("switch.sh", extra, args...)
			if e.code != 0 {
				t.Fatalf("exit %d\n%s", e.code, e.out)
			}
			if got := tree(t, f.root); got != before {
				t.Fatalf("the dry run changed the root:\nbefore\n%s\nafter\n%s", before, got)
			}
			if got := tree(t, f.staged); got != beforeStaged {
				t.Fatal("the dry run changed the staged folder")
			}
			checkDockerReadOnly(t, e)
			for _, want := range []string{"would run: docker compose stop potluck", "would run: docker compose up -d potluck",
				"would run: mv " + shPath(filepath.Join(f.root, "programs")) + "/0.1.13.next",
				"no " + shPath(filepath.Join(f.root, "programs")) + "/0.1.13 yet", "image: llm-scheduler:new", "every check passed"} {
				if !strings.Contains(e.out, want) {
					t.Errorf("output lacks %q:\n%s", want, e.out)
				}
			}
			for _, l := range e.log("curl.log") {
				if !strings.Contains(l, "/api/status") {
					t.Errorf("dry run called curl %s", l)
				}
			}
		})
	}
}

func TestSwitchDryRunReportsEveryFailedCheck(t *testing.T) {
	e := newEnv(t)
	f := newSwitch(t, e)
	write(t, filepath.Join(e.fake, "loaded"), "", 0o644)
	os.MkdirAll(filepath.Join(f.root, "data.bak-pre-v117"), 0o755)
	before := tree(t, f.root)
	e.run("switch.sh", []string{"POTLUCK_ROOT=" + shPath(f.root)}, append([]string{"--dry-run"}, f.args()...)...)
	if e.code != 1 {
		t.Fatalf("exit %d, want 1\n%s", e.code, e.out)
	}
	for _, want := range []string{"SOMETHING LOADED OR QUEUED: stop", "data.bak-pre-v117 exists: stop", "would run: docker compose stop potluck", "a check FAILED"} {
		if !strings.Contains(e.out, want) {
			t.Errorf("output lacks %q:\n%s", want, e.out)
		}
	}
	if tree(t, f.root) != before {
		t.Fatal("changed the root")
	}
	checkDockerReadOnly(t, e)
}

// The control: the same harness sees the real run change what it changes.
func TestSwitchRealRunChanges(t *testing.T) {
	e := newEnv(t)
	f := newSwitch(t, e)
	e.run("switch.sh", []string{"POTLUCK_ROOT=" + shPath(f.root)}, f.args()...)
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.out)
	}
	if _, err := os.Stat(filepath.Join(f.root, "programs", "0.1.13", "agent", "SHA256SUMS")); err != nil {
		t.Fatal("0.1.13 not in place:", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "programs", "0.1.12", "release.json")); err != nil {
		t.Fatal("0.1.12 moved:", err)
	}
	b, _ := os.ReadFile(filepath.Join(f.root, "compose", "docker-compose.override.yml"))
	if !strings.Contains(string(b), "image: llm-scheduler:new") {
		t.Fatalf("override: %s", b)
	}
	if _, err := os.Stat(filepath.Join(f.root, "data.bak-pre-v117", "potluck.db")); err != nil {
		t.Fatal(err)
	}
	log := strings.Join(e.log("docker.log"), "\n")
	if !strings.Contains(log, "compose stop potluck") || !strings.Contains(log, "compose up -d potluck") {
		t.Fatal(log)
	}
}

// ---------------------------------------------------- docker-agent-update.sh

func newUpdate(t *testing.T, e *env) string {
	bin := filepath.Join(t.TempDir(), "potluck-agent-linux-amd64")
	write(t, bin, "#!/bin/sh\necho 0.1.13\n", 0o755)
	write(t, filepath.Join(e.node, "potluck-agent-run-0.1.12.sh"),
		"docker run -d --name potluck-agent --network host potluck-agent:0.1.12 --potluck 192.0.2.1:3122\n", 0o644)
	return bin
}

func TestDockerAgentUpdateDryRunChangesNothing(t *testing.T) {
	for _, mode := range []string{"flag", "env"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			bin := newUpdate(t, e)
			before := tree(t, e.node)
			extra := []string{"FROM_REL=0.1.12"}
			args := []string{"admin@192.0.2.4", shPath(bin), "0.1.13-abc1234"}
			if mode == "flag" {
				args = append([]string{"--dry-run"}, args...)
			} else {
				extra = append(extra, "DRY_RUN=1")
			}
			e.run("docker-agent-update.sh", extra, args...)
			if e.code != 0 {
				t.Fatalf("exit %d\n%s", e.code, e.out)
			}
			if got := tree(t, e.node); got != before {
				t.Fatalf("the dry run changed the node:\nbefore\n%s\nafter\n%s", before, got)
			}
			if l := e.log("scp.log"); len(l) != 0 {
				t.Fatalf("dry run copied: %v", l)
			}
			checkDockerReadOnly(t, e)
			for _, l := range e.log("ssh.log") {
				if strings.Contains(l, "mkdir") || strings.Contains(l, "docker build") || strings.Contains(l, "rename") {
					t.Errorf("dry run sent %q", l)
				}
			}
			for _, want := range []string{"running image potluck-agent:0.1.12", "| docker run -d --name potluck-agent --network host potluck-agent:0.1.13-abc1234 --potluck",
				"would run: scp", "> docker build -q -t potluck-agent:0.1.13-abc1234", "> docker rename potluck-agent potluck-agent-pre-0.1.13-abc1234",
				"nothing was changed"} {
				if !strings.Contains(e.out, want) {
					t.Errorf("output lacks %q:\n%s", want, e.out)
				}
			}
		})
	}
}

func TestDockerAgentUpdateDryRunRefusesABusyContainer(t *testing.T) {
	e := newEnv(t)
	bin := newUpdate(t, e)
	write(t, filepath.Join(e.fake, "extra-proc"), "", 0o644)
	e.run("docker-agent-update.sh", []string{"FROM_REL=0.1.12"}, "--dry-run", "admin@192.0.2.4", shPath(bin), "0.1.13-abc1234")
	if e.code != 1 || !strings.Contains(e.out, "runs something besides the agent: stop") {
		t.Fatalf("exit %d\n%s", e.code, e.out)
	}
	checkDockerReadOnly(t, e)
}

func TestDockerAgentUpdateRealRunChanges(t *testing.T) {
	e := newEnv(t)
	bin := newUpdate(t, e)
	e.run("docker-agent-update.sh", []string{"FROM_REL=0.1.12"}, "admin@192.0.2.4", shPath(bin), "0.1.13-abc1234")
	if e.code != 0 {
		t.Fatalf("exit %d\n%s", e.code, e.out)
	}
	if _, err := os.Stat(filepath.Join(e.node, "potluck-agent-0.1.13-abc1234", "potluck-agent-linux-amd64")); err != nil {
		t.Fatal("binary not copied:", err)
	}
	b, err := os.ReadFile(filepath.Join(e.node, "potluck-agent-run-0.1.13-abc1234.sh"))
	if err != nil || !strings.Contains(string(b), "potluck-agent:0.1.13-abc1234 --potluck") {
		t.Fatalf("new run script: %s %v", b, err)
	}
	log := strings.Join(e.log("docker.log"), "\n")
	for _, want := range []string{"build -q -t potluck-agent:0.1.13-abc1234 .", "rename potluck-agent potluck-agent-pre-0.1.13-abc1234", "stop potluck-agent-pre-0.1.13-abc1234", "run -d --name potluck-agent"} {
		if !strings.Contains(log, want) {
			t.Errorf("docker log lacks %q:\n%s", want, log)
		}
	}
}

// statefulDocker is a node's docker with containers as files under
// $FAKE_DIR/c (the file holds the image). A rename onto a taken name fails,
// as docker's does. FAKE_FAIL is a pattern of a command line that fails.
const statefulDocker = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/docker.log"
if [ -n "${FAKE_FAIL:-}" ]; then
	case "$*" in $FAKE_FAIL) echo "fake docker: failed" >&2; exit 1 ;; esac
fi
c=$FAKE_DIR/c
case "$1" in
	top) [ -f "$c/$2" ] || exit 1; echo "PID COMMAND"; echo "1 docker-init"; echo "7 potluck-agent" ;;
	inspect) [ -f "$c/$2" ] || exit 1
		case "$*" in *Config.Image*) cat "$c/$2" ;; *) echo '["--potluck","192.0.2.1:3122"]' ;; esac ;;
	run) case "$2" in
		--rm) echo 0.1.13 ;;
		*) [ ! -e "$c/potluck-agent" ] || exit 1
			for a; do case $a in potluck-agent:*) echo "$a" > "$c/potluck-agent" ;; esac; done ;;
		esac ;;
	rename) [ -f "$c/$2" ] && [ ! -e "$c/$3" ] || { echo "fake docker: name in use" >&2; exit 1; }
		mv "$c/$2" "$c/$3" ;;
esac
exit 0
`

const (
	tagA = "0.1.13-aaaaaaa"
	tagB = "0.1.13-bbbbbbb"
)

func newStateful(t *testing.T, e *env) string {
	bin := newUpdate(t, e)
	write(t, filepath.Join(e.bin, "docker"), statefulDocker, 0o755)
	write(t, filepath.Join(e.fake, "c", "potluck-agent"), "potluck-agent:0.1.12\n", 0o644)
	return bin
}

func (e *env) containers() map[string]string {
	m := map[string]string{}
	files, _ := os.ReadDir(filepath.Join(e.fake, "c"))
	for _, f := range files {
		b, _ := os.ReadFile(filepath.Join(e.fake, "c", f.Name()))
		m[f.Name()] = strings.TrimSpace(string(b))
	}
	return m
}

// nothingRemoved: no command that removes or prunes was sent to docker.
// ("run --rm" removes only the container that run makes.)
func nothingRemoved(t *testing.T, e *env) {
	t.Helper()
	for _, l := range e.log("docker.log") {
		f := strings.Fields(l)
		if f[0] == "rm" || f[0] == "rmi" || strings.Contains(l, "prune") || (len(f) > 1 && (f[1] == "rm" || f[1] == "remove")) {
			t.Errorf("removed something: docker %s", l)
		}
	}
}

// remoteShells are the shells the node's part is run under, where present.
func remoteShells(t *testing.T) []string {
	var out []string
	for _, s := range []string{"sh", "dash", "bash", "busybox sh"} {
		if _, err := exec.LookPath(strings.Fields(s)[0]); err == nil {
			out = append(out, s)
		} else {
			t.Logf("no %s here", s)
		}
	}
	return out
}

// Update to A, to B, then back to A, and to B again. The third step's FROM_REL
// is the tag the node runs, or A itself (the template and the new run script
// are then one file).
func TestDockerAgentUpdateBackToATagUsedBefore(t *testing.T) {
	for _, shell := range remoteShells(t) {
		for _, from := range []string{tagB, tagA} {
			t.Run(shell+" from "+from, func(t *testing.T) {
				e := newEnv(t)
				bin := newStateful(t, e)
				for i, s := range [][2]string{{"0.1.12", tagA}, {tagA, tagB}, {from, tagA}, {tagA, tagB}} {
					if i > 0 {
						time.Sleep(1100 * time.Millisecond) // the kept name has seconds
					}
					before := e.containers()
					e.run("docker-agent-update.sh", []string{"FAKE_SH=" + shell, "FROM_REL=" + s[0]}, "admin@192.0.2.4", shPath(bin), s[1])
					if e.code != 0 || !strings.Contains(e.out, "done ") {
						t.Fatalf("step %d: exit %d\n%s", i, e.code, e.out)
					}
					after := e.containers()
					if after["potluck-agent"] != "potluck-agent:"+s[1] {
						t.Fatalf("step %d: running %q\n%s", i, after["potluck-agent"], e.out)
					}
					// one new kept container with the old image; the others as before
					kept := 0
					for name, image := range after {
						if name == "potluck-agent" || before[name] == image {
							continue
						}
						kept++
						if !strings.HasPrefix(name, "potluck-agent-pre-"+s[1]+"-") || image != before["potluck-agent"] {
							t.Errorf("step %d: kept %s %s", i, name, image)
						}
					}
					if kept != 1 || len(after) != len(before)+1 {
						t.Fatalf("step %d: %v -> %v", i, before, after)
					}
					b, _ := os.ReadFile(filepath.Join(e.node, "potluck-agent-run-"+s[1]+".sh"))
					if !strings.Contains(string(b), "potluck-agent:"+s[1]+" --potluck") {
						t.Fatalf("step %d: run script %q", i, b)
					}
				}
				nothingRemoved(t, e)
				for _, l := range e.log("docker.log") {
					t.Log("docker " + l)
				}
			})
		}
	}
}

// A failure of any step on the node: exit 1, one error line, never "done".
func TestDockerAgentUpdateFailedStepIsLoud(t *testing.T) {
	file := func(e *env, dir, name, body string) { write(e.t, filepath.Join(dir, name), body, 0o755) }
	steps := []struct {
		name  string
		fail  string // FAKE_FAIL
		setup func(e *env)
		dry   bool
		// untouched: the old agent must not have been renamed or stopped
		untouched bool
	}{
		{name: "run script check", setup: func(e *env) { os.Remove(filepath.Join(e.node, "potluck-agent-run-0.1.12.sh")) }},
		{name: "ssh", setup: func(e *env) { file(e, e.bin, "ssh", "#!/bin/sh\nexit 255\n") }},
		{name: "top", fail: "top *"},
		{name: "mkdir", setup: func(e *env) { file(e, e.node, "potluck-agent-"+tagA, "a file\n") }},
		{name: "scp", setup: func(e *env) { file(e, e.bin, "scp", "#!/bin/sh\nexit 1\n") }},
		{name: "sha256", setup: func(e *env) {
			file(e, e.bin, "scp", "#!/bin/sh\nfor a; do :; done\necho broken > \"$FAKE_NODE/${a#*:}\"\n")
		}},
		{name: "inspect image", fail: "inspect *Config.Image*"},
		{name: "inspect args", fail: "inspect *Args*"},
		{name: "build", fail: "build *"},
		{name: "version", fail: "run --rm *"},
		{name: "rename", fail: "rename *"},
		{name: "update", fail: "update *"},
		{name: "stop", fail: "stop *"},
		{name: "template without the tag", untouched: true, setup: func(e *env) {
			file(e, e.node, "potluck-agent-run-0.1.12.sh", "docker run -d --name potluck-agent other:1 x\n")
		}},
		// a folder in its place: also root cannot write it
		{name: "run script not writable", untouched: true, setup: func(e *env) {
			file(e, e.node, filepath.Join("potluck-agent-run-"+tagA+".sh", "x"), "")
		}},
		{name: "run", fail: "run -d *"},
		{name: "ps", fail: "ps *"},
		{name: "dry inspect image", fail: "inspect *Config.Image*", dry: true},
		{name: "dry inspect args", fail: "inspect *Args*", dry: true},
		{name: "dry sed", dry: true, setup: func(e *env) { file(e, e.bin, "sed", "#!/bin/sh\nexit 1\n") }},
	}
	for _, shell := range remoteShells(t) {
		for _, s := range steps {
			t.Run(shell+" "+s.name, func(t *testing.T) {
				e := newEnv(t)
				bin := newStateful(t, e)
				// a kept container of an earlier update to the same tag
				write(t, filepath.Join(e.fake, "c", "potluck-agent-pre-"+tagA), "potluck-agent:0.1.11\n", 0o644)
				if s.setup != nil {
					s.setup(e)
				}
				args := []string{"admin@192.0.2.4", shPath(bin), tagA}
				if s.dry {
					args = append([]string{"--dry-run"}, args...)
				}
				e.run("docker-agent-update.sh", []string{"FAKE_SH=" + shell, "FAKE_FAIL=" + s.fail, "FROM_REL=0.1.12"}, args...)
				if e.code != 1 {
					t.Fatalf("exit %d, want 1\n%s", e.code, e.out)
				}
				errors := 0
				for _, l := range strings.Split(e.out, "\n") {
					if strings.HasPrefix(l, "done ") || strings.HasPrefix(l, "DRY RUN done") {
						t.Errorf("says done:\n%s", e.out)
					}
					if strings.HasPrefix(l, "error: ") {
						errors++
					}
				}
				if errors != 1 {
					t.Errorf("%d error lines:\n%s", errors, e.out)
				}
				if e.containers()["potluck-agent-pre-"+tagA] != "potluck-agent:0.1.11" {
					t.Errorf("the older kept container changed: %v", e.containers())
				}
				nothingRemoved(t, e)
				if s.untouched {
					oldAgentUntouched(t, e)
				}
			})
		}
	}
}

// oldAgentUntouched: the agent still runs under its name, and docker got no
// rename, update or stop.
func oldAgentUntouched(t *testing.T, e *env) {
	t.Helper()
	if got := e.containers()["potluck-agent"]; got != "potluck-agent:0.1.12" {
		t.Errorf("running %q: %v", got, e.containers())
	}
	for _, l := range e.log("docker.log") {
		if f := strings.Fields(l); f[0] == "rename" || f[0] == "update" || f[0] == "stop" {
			t.Errorf("the old agent was touched: docker %s", l)
		}
	}
}

// The dry run says when the new run script would not do.
func TestDockerAgentUpdateDryRunReportsAnUnusableRunScript(t *testing.T) {
	for want, setup := range map[string]func(e *env){
		"would NOT name potluck-agent:" + tagA: func(e *env) {
			write(e.t, filepath.Join(e.node, "potluck-agent-run-0.1.12.sh"), "docker run -d --name potluck-agent other:1 x\n", 0o644)
		},
		"can NOT be written": func(e *env) {
			write(e.t, filepath.Join(e.node, "potluck-agent-run-"+tagA+".sh", "x"), "", 0o644)
		},
	} {
		e := newEnv(t)
		bin := newStateful(t, e)
		setup(e)
		e.run("docker-agent-update.sh", []string{"FROM_REL=0.1.12"}, "--dry-run", "admin@192.0.2.4", shPath(bin), tagA)
		if e.code != 0 || !strings.Contains(e.out, want) {
			t.Fatalf("%s: exit %d\n%s", want, e.code, e.out)
		}
		oldAgentUntouched(t, e)
	}
}

// The error line is on stderr, and stdout has no "done".
func TestDockerAgentUpdateErrorOnStderr(t *testing.T) {
	e := newEnv(t)
	bin := newStateful(t, e)
	abs, _ := filepath.Abs("docker-agent-update.sh")
	cmd := exec.Command(e.bash, "-c", `PATH="$FAKE_BIN:$PATH"; exec bash "$0" "$@"`, shPath(abs), "admin@192.0.2.4", shPath(bin), tagA)
	cmd.Env = append(os.Environ(), "FAKE_BIN="+shPath(e.bin), "FAKE_DIR="+shPath(e.fake), "FAKE_NODE="+shPath(e.node), "FAKE_FAIL=build *", "FROM_REL=0.1.12")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil || !strings.Contains(stderr.String(), "error: the update failed") ||
		strings.Contains(stdout.String(), "error: ") || strings.Contains(stdout.String(), "done ") {
		t.Fatalf("%v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
}

func TestScriptsParse(t *testing.T) {
	b := findBash()
	if b == "" {
		t.Skip("no bash")
	}
	for _, s := range []string{"switch.sh", "docker-agent-update.sh", "build.sh", "readiness.sh", "ui-served.sh", "scheduler-platform-check.sh", "twin-script-tests.sh"} {
		abs, _ := filepath.Abs(s)
		if out, err := exec.Command(b, "-n", shPath(abs)).CombinedOutput(); err != nil {
			t.Errorf("bash -n %s: %v %s", s, err, out)
		}
	}
}

// uiDocker is the fake docker for ui-served.sh: it logs, and for the node
// runs it does what the real container would do to the work folder (the
// mirror writes one module; a FAKE_KILL run stops the script with TERM, an
// early exit with the folder made).
const uiDocker = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/docker.log"
w=
for a; do case $a in *:/w) w=${a%:/w} ;; esac; done
case "$*" in
	*mirror.mjs*)
		[ -n "${FAKE_KILL:-}" ] && kill -TERM $PPID
		[ -n "$w" ] && mkdir -p "$w/internal/api/ui" && echo 'export const a = 1;' > "$w/internal/api/ui/app.js" ;;
esac
exit 0
`

// TestUIServedLeavesNoFolder: ui-served.sh removes its work folder on every
// exit, from inside a container under NODE_DOCKER_NET (where the node
// container could have made root-owned files), runs node as this user, and
// checks the modules in the container too.
func TestUIServedLeavesNoFolder(t *testing.T) {
	e := newEnv(t)
	write(t, filepath.Join(e.bin, "docker"), uiDocker, 0o755)
	tmp := t.TempDir()
	uiExec := filepath.Join(t.TempDir(), "ui-exec.mjs")
	write(t, uiExec, "// fake\n", 0o644)
	for _, extra := range [][]string{
		{"NODE_DOCKER_NET=copy-net"},
		{"NODE_DOCKER_NET=copy-net", "FAKE_KILL=1"}, // an early exit, the folder made
	} {
		os.Remove(filepath.Join(e.fake, "docker.log"))
		env := append([]string{"TMPDIR=" + shPath(tmp), "UI_EXEC=" + shPath(uiExec)}, extra...)
		e.run("ui-served.sh", env, "http://192.0.2.9:8080")
		left, _ := filepath.Glob(filepath.Join(tmp, "uiserved.*"))
		if len(left) != 0 {
			t.Fatalf("%v: left behind %v\n%s", extra, left, e.out)
		}
		log := strings.Join(e.log("docker.log"), "\n")
		if !strings.Contains(log, "rm -rf -- /t/uiserved.") {
			t.Errorf("%v: no removal inside a container:\n%s", extra, log)
		}
		if !strings.Contains(log, "--network copy-net --user ") {
			t.Errorf("node does not run as this user:\n%s", log)
		}
		if len(extra) == 1 && (!strings.Contains(log, "node --check check.mjs") || !strings.Contains(e.out, "modules that do not parse: 0")) {
			t.Errorf("modules not checked in the container:\n%s\n%s", log, e.out)
		}
		if len(extra) == 2 && e.code != 130 {
			t.Errorf("TERM: exit %d\n%s", e.code, e.out)
		}
	}
}

// TestUIServedRemovesNothingWithoutItsFolder: when mktemp fails, or gives
// anything but a fresh uiserved.* folder (empty, ".", a relative path, an
// existing folder of another name, a path with "..", a link), the script
// stops before it sets its trap: it removes nothing (the folder it runs in
// is untouched) and mounts nothing into a container. Missing settings
// stop it before mktemp.
func TestUIServedRemovesNothingWithoutItsFolder(t *testing.T) {
	uiExec := filepath.Join(t.TempDir(), "ui-exec.mjs")
	write(t, uiExec, "// fake\n", 0o644)
	other := t.TempDir()
	linkTarget := t.TempDir()
	link := filepath.Join(t.TempDir(), "uiserved.link")
	if err := os.Symlink(linkTarget, link); err != nil {
		t.Skip("no symlinks here")
	}
	for _, c := range []struct {
		name   string
		mktemp *string // nil: the real mktemp
		extra  []string
	}{
		{"mktemp fails", nil, []string{"TMPDIR=/does-not-exist"}},
		{"empty", ptr(""), nil},
		{"dot", ptr("."), nil},
		{"relative", ptr("uiserved.abc"), nil},
		{"another folder", ptr(shPath(other)), nil},
		{"dot-dot", ptr(shPath(other) + "/uiserved.x/.."), nil},
		{"a link", ptr(shPath(link)), nil},
		{"no UI_EXEC", nil, []string{"UI_EXEC="}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			write(t, filepath.Join(e.bin, "docker"), uiDocker, 0o755)
			if c.mktemp != nil {
				write(t, filepath.Join(e.bin, "mktemp"), "#!/bin/sh\nprintf '%s\\n' \"$FAKE_MKTEMP\"\n", 0o755)
			}
			cwd := t.TempDir() // the caller's folder: must survive
			write(t, filepath.Join(cwd, "keep.txt"), "keep", 0o644)
			os.MkdirAll(filepath.Join(cwd, "sub"), 0o755)
			write(t, filepath.Join(cwd, "uiserved.abc", "keep.txt"), "keep", 0o644)
			write(t, filepath.Join(other, "keep.txt"), "keep", 0o644)
			write(t, filepath.Join(linkTarget, "keep.txt"), "keep", 0o644)
			e.dir = cwd
			env := []string{"NODE_DOCKER_NET=copy-net", "UI_EXEC=" + shPath(uiExec)}
			if c.mktemp != nil {
				env = append(env, "FAKE_MKTEMP="+*c.mktemp)
			}
			e.run("ui-served.sh", append(env, c.extra...), "http://192.0.2.9:8080")
			if e.code == 0 {
				t.Fatalf("exit 0:\n%s", e.out)
			}
			for _, p := range []string{filepath.Join(cwd, "keep.txt"), filepath.Join(cwd, "sub"), filepath.Join(cwd, "uiserved.abc", "keep.txt"),
				filepath.Join(other, "keep.txt"), filepath.Join(linkTarget, "keep.txt")} {
				if _, err := os.Stat(p); err != nil {
					t.Fatalf("%s was removed:\n%s", p, e.out)
				}
			}
			if log := e.log("docker.log"); len(log) != 0 {
				t.Fatalf("docker ran: %v", log)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// TestReadinessRefusesUnsafeFolders: readiness.sh stops before any docker
// command when HOME (where the copy's folder goes, removed as root) is
// empty or relative, or a folder it mounts does not exist.
func TestReadinessRefusesUnsafeFolders(t *testing.T) {
	prog, src := t.TempDir(), t.TempDir()
	for _, c := range []struct {
		name      string
		home      string
		prog, src string
	}{
		{"empty HOME", "", prog, src},
		{"relative HOME", "home", prog, src},
		{"no src tree", "/home/x", prog, filepath.Join(src, "missing")},
		{"no programs root", "/home/x", filepath.Join(prog, "missing"), src},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.dir = t.TempDir()
			e.run("readiness.sh", []string{"HOME=" + c.home}, "img:1", shPath(c.prog), shPath(c.src))
			if e.code == 0 {
				t.Fatalf("exit 0:\n%s", e.out)
			}
			if log := e.log("docker.log"); len(log) != 0 {
				t.Fatalf("docker ran: %v\n%s", log, e.out)
			}
		})
	}
}
