package releasescripts

// scheduler-platform-check.sh at each release's readiness: the real script
// under bash, with real jq and sha256sum and a fake docker whose "image" is a
// folder (docker cp copies from it, `docker run ... ldd` prints a canned
// answer), and real curl against a stub HTTP server that serves only the
// manifest route (the store is read through the API only; no store folder
// exists in these tests). It reports CURRENT only when the platform's files
// equal the image's llama-server and the libraries it loads from its own
// folder.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// schedDocker keeps containers as files $FAKE_DIR/containers/<name>
// holding their potluck.schedcheck label; rm logs each name it removes.
const schedDocker = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/docker.log"
mkdir -p "$FAKE_DIR/containers"
label_of() { # --label potluck.schedcheck=<id> among the args
	l=; while [ $# -gt 0 ]; do [ "$1" = --label ] && l=${2#potluck.schedcheck=}; shift; done; printf %s "$l"
}
name_of() { n=; while [ $# -gt 0 ]; do [ "$1" = --name ] && n=$2; shift; done; printf %s "$n"; }
case "$1" in
	image)
		[ -f "$FAKE_DIR/no-image" ] && exit 1
		case "$*" in *RepoDigests*) echo '[]' ;; *) echo sha256:feedface ;; esac ;;
	create)
		n=$(name_of "$@"); [ -n "$n" ] || { echo "create without --name" >&2; exit 3; }
		[ -e "$FAKE_DIR/containers/$n" ] && { echo "name in use" >&2; exit 1; }
		label_of "$@" > "$FAKE_DIR/containers/$n"; echo cid-$n ;;
	cp) [ "$2" = -L ] || { echo "docker cp without -L copies a symlink, not the library" >&2; exit 3; }
		c=${3%%:*}; [ -e "$FAKE_DIR/containers/$c" ] || { echo "no container $c" >&2; exit 1; }
		src=${3#*:}; [ -f "$FAKE_IMG$src" ] || exit 1; cp "$FAKE_IMG$src" "$4" ;;
	run)
		n=$(name_of "$@"); [ -n "$n" ] && label_of "$@" > "$FAKE_DIR/containers/$n"
		if [ -n "${FAKE_SLOW:-}" ]; then touch "$FAKE_DIR/in-ldd"; sleep "$FAKE_SLOW"; fi
		cat "$FAKE_DIR/ldd"; rc=$?
		[ -n "$n" ] && rm -f "$FAKE_DIR/containers/$n" # --rm
		exit $rc ;;
	container)
		[ "$2" = inspect ] || exit 1
		for n; do :; done; [ -e "$FAKE_DIR/containers/$n" ] || exit 1; cat "$FAKE_DIR/containers/$n"; echo ;;
	rm) shift; while [ $# -gt 0 ] && [ "${1#-}" != "$1" ]; do shift; done
		for n; do [ -e "$FAKE_DIR/containers/$n" ] || exit 1; rm -f "$FAKE_DIR/containers/$n"; echo "$n" >> "$FAKE_DIR/removed"; done ;;
esac
exit 0
`

const systemLDD = `	linux-vdso.so.1 (0x00007ffc)
	libcuda.so.1 => not found
	libcudart.so.13 => /usr/local/cuda/lib64/libcudart.so.13 (0x00007f01)
	libcublas.so.13 => /usr/local/cuda/lib64/libcublas.so.13 (0x00007f02)
	libgomp.so.1 => /lib/x86_64-linux-gnu/libgomp.so.1 (0x00007f03)
	libstdc++.so.6 => /lib/x86_64-linux-gnu/libstdc++.so.6 (0x00007f04)
	libc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x00007f05)
	/lib64/ld-linux-x86-64.so.2 (0x00007f06)
`

type schedFix struct {
	t                    *testing.T
	bash, bin, fake, img string
	tmp, out             string
	code                 int
	api                  string // the stub scheduler's base URL

	mu        sync.Mutex
	manifests map[string][]byte // "<engine>/<build>" -> the manifest route's answer
	requests  []string          // every request the stub saw: "METHOD path"
	auths     []string          // the Authorization header of each manifest request
}

func newSchedFix(t *testing.T) *schedFix {
	t.Helper()
	b := findBash()
	if b == "" || runtime.GOOS == "windows" {
		t.Skip("runs on Linux under bash (tested in a Linux container)")
	}
	for _, tool := range []string{"jq", "sha256sum", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	d := t.TempDir()
	f := &schedFix{t: t, bash: b, bin: filepath.Join(d, "bin"), fake: filepath.Join(d, "fake"), img: filepath.Join(d, "img"),
		tmp: t.TempDir(), manifests: map[string][]byte{}}
	for _, p := range []string{f.bin, f.fake, f.img} {
		os.MkdirAll(p, 0o755)
	}
	// The stub scheduler: GET /api/pool/engines/{engine}/{build}/manifest only.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		http.Error(w, `{"error":{"code":404}}`, http.StatusNotFound)
	})
	mux.HandleFunc("GET /api/pool/engines/{engine}/{build}/manifest", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		m, ok := f.manifests[r.PathValue("engine")+"/"+r.PathValue("build")]
		f.mu.Unlock()
		if !ok {
			http.Error(w, `{"error":{"code":404,"message":"no engine build"}}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(m)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.api = srv.URL + "/"
	write(t, filepath.Join(f.bin, "docker"), schedDocker, 0o755)
	write(t, filepath.Join(f.img, "usr/local/bin/llama-server-rpc"), "server v1\n", 0o755)
	write(t, filepath.Join(f.fake, "ldd"), systemLDD, 0o644)
	return f
}

// build serves the manifest of llama/<b> with the given scheduler-platform
// files (nil: no such platform), with lower-case sha256 as the store writes
// them (hex.EncodeToString).
func (f *schedFix) build(b string, files map[string]string) {
	f.t.Helper()
	plats := map[string]any{"linux-amd64-cuda": map[string]any{"files": []any{map[string]any{"path": "llama-server", "sha256": sha([]byte("cuda")), "size": 4}}}}
	if files != nil {
		var fs []any
		for p, body := range files {
			fs = append(fs, map[string]any{"path": p, "sha256": sha([]byte(body)), "size": len(body), "mode": "0755"})
		}
		plats["scheduler-linux-x86_64"] = map[string]any{"files": fs}
	}
	j, _ := json.Marshal(map[string]any{"schema": 1, "engine": "llama", "build": b, "runtime": "program", "platforms": plats})
	f.mu.Lock()
	f.manifests["llama/"+b] = j
	f.mu.Unlock()
}

func (f *schedFix) run(builds ...string) {
	f.t.Helper()
	abs, _ := filepath.Abs("scheduler-platform-check.sh")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bash, append([]string{abs, "llm-scheduler:v1", f.api}, builds...)...)
	cmd.Env = append(os.Environ(), "PATH="+f.bin+":"+os.Getenv("PATH"), "FAKE_DIR="+f.fake, "FAKE_IMG="+f.img, "TMPDIR="+f.tmp)
	out, err := cmd.CombinedOutput()
	f.out, f.code = string(out), 0
	if ee, ok := err.(*exec.ExitError); ok {
		f.code = ee.ExitCode()
	} else if err != nil {
		f.t.Fatal(err)
	}
}

// done: the container made by docker create is removed, no work folder is
// left, docker was only read from, and the scheduler was asked only GETs of
// the manifest route.
func (f *schedFix) done() {
	f.t.Helper()
	f.mu.Lock()
	for _, r := range f.requests {
		if !strings.HasPrefix(r, "GET /api/pool/engines/") || !strings.HasSuffix(r, "/manifest") {
			f.t.Errorf("the check asked the scheduler %q: only GET of the manifest route is allowed", r)
		}
	}
	f.mu.Unlock()
	id := f.runID()
	own := "plk-schedcheck-" + id + "-c"
	// Removed: exactly this run's create container (the ldd one removes itself, --rm).
	if got := f.removed(); len(got) != 1 || got[0] != own {
		f.t.Errorf("docker rm removed %v, want exactly [%s]", got, own)
	}
	if left := f.containers(); len(left) != 0 {
		for _, n := range left {
			if strings.Contains(n, id) {
				f.t.Errorf("container %s of this run left behind", n)
			}
		}
	}
	if left, _ := os.ReadDir(f.tmp); len(left) != 0 {
		f.t.Errorf("work folder left: %s", left[0].Name())
	}
	log, _ := os.ReadFile(filepath.Join(f.fake, "docker.log"))
	label := "--label potluck.schedcheck=" + id
	for _, l := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		switch w := strings.Fields(l); w[0] {
		case "image", "cp", "container":
		case "rm":
			if l != "rm -f -v "+own {
				f.t.Errorf("docker %s: only rm -f -v %s is allowed", l, own)
			}
		case "create":
			if !strings.Contains(l, "--name "+own+" ") || !strings.Contains(l, label+" ") {
				f.t.Errorf("docker create without this run's name and label: %s", l)
			}
		case "run":
			for _, flag := range []string{"--rm", "--name plk-schedcheck-" + id + "-ldd", label, "--network none",
				"--memory 256m", "--memory-swap 256m", "--pids-limit 64", "--cpus 1", "--entrypoint env sha256:feedface -i ", " ldd "} {
				if !strings.Contains(l, flag) {
					f.t.Errorf("docker run lacks %q: %s", flag, l)
				}
			}
		default:
			f.t.Errorf("docker %s: the check only reads", w[0])
		}
	}
}

var runIDRe = regexp.MustCompile(`(?m)^run id ([0-9a-f]{12}) `)

// runID is the run id the script printed.
func (f *schedFix) runID() string {
	f.t.Helper()
	m := runIDRe.FindStringSubmatch(f.out)
	if m == nil {
		f.t.Fatalf("no run id in the output:\n%s", f.out)
	}
	return m[1]
}

func (f *schedFix) removed() []string {
	b, _ := os.ReadFile(filepath.Join(f.fake, "removed"))
	return strings.Fields(string(b))
}

func (f *schedFix) containers() []string {
	es, _ := os.ReadDir(filepath.Join(f.fake, "containers"))
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// leftover is a container another run left: same name form, another run id.
func (f *schedFix) leftover(id string) string {
	n := "plk-schedcheck-" + id + "-c"
	write(f.t, filepath.Join(f.fake, "containers", n), id, 0o644)
	return n
}

func (f *schedFix) want(code int, says ...string) {
	f.t.Helper()
	if f.code != code {
		f.t.Errorf("exit %d, want %d\n%s", f.code, code, f.out)
	}
	for _, s := range says {
		if !strings.Contains(f.out, s) {
			f.t.Errorf("output lacks %q:\n%s", s, f.out)
		}
	}
}

func TestSchedulerPlatformCheckCurrent(t *testing.T) {
	f := newSchedFix(t)
	f.build("b-lib1111111", map[string]string{"llama-server": "server v1\n"})
	f.run("llama/b-lib1111111")
	f.want(0, "llama/b-lib1111111: CURRENT", "VERDICT: CURRENT",
		"image llm-scheduler:v1 id sha256:feedface", "libcuda.so.1: not found here (the GPU driver's",
		"libcudart.so.13 => /usr/local/cuda/lib64/libcudart.so.13 (the image's own system or CUDA library")
	f.done()
}

func TestSchedulerPlatformCheckStale(t *testing.T) {
	ownLib := systemLDD + "\tlibggml.so => /usr/local/bin/libggml.so (0x1)\n"
	cases := []struct {
		name  string
		setup func(f *schedFix)
		says  string
	}{
		{"the image's llama-server changed", func(f *schedFix) {
			f.build("b", map[string]string{"llama-server": "server v0\n"})
		}, "llama-server: image " + sha([]byte("server v1\n"))},
		{"no llama-server in the platform", func(f *schedFix) {
			f.build("b", map[string]string{"libx.so": "x\n"})
			write(t, filepath.Join(f.img, "usr/local/bin/libx.so"), "x\n", 0o644)
		}, "llama-server: not in the platform"},
		{"a library from the program's folder is missing", func(f *schedFix) {
			f.build("b", map[string]string{"llama-server": "server v1\n"})
			write(t, filepath.Join(f.img, "usr/local/bin/libggml.so"), "lib\n", 0o644)
			write(t, filepath.Join(f.fake, "ldd"), ownLib, 0o644)
		}, "libggml.so: the binary needs it from its own folder, the platform lacks it"},
		{"a library the image lacks", func(f *schedFix) {
			f.build("b", map[string]string{"llama-server": "server v1\n"})
			write(t, filepath.Join(f.fake, "ldd"), systemLDD+"\tlibllama.so => not found\n", 0o644)
		}, "libllama.so: the binary needs it from its own folder"},
		{"a packed library the image changed", func(f *schedFix) {
			f.build("b", map[string]string{"llama-server": "server v1\n", "libggml.so": "old\n"})
			write(t, filepath.Join(f.img, "usr/local/bin/libggml.so"), "new\n", 0o644)
			write(t, filepath.Join(f.fake, "ldd"), ownLib, 0o644)
		}, "libggml.so: image " + sha([]byte("new\n"))},
		{"the platform is missing from the manifest", func(f *schedFix) {
			f.build("b", nil)
		}, "scheduler-linux-x86_64: not in the build's manifest"},
		{"a packed file the image no longer has", func(f *schedFix) {
			f.build("b", map[string]string{"llama-server": "server v1\n", "libold.so": "old\n"})
		}, "libold.so: not in the image's /usr/local/bin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newSchedFix(t)
			c.setup(f)
			f.run("llama/b")
			f.want(1, "llama/b: STALE", c.says, "VERDICT: STALE")
			f.done()
		})
	}
}

// TestSchedulerPlatformCheckOwnLibrary: a library the binary loads from its
// own folder, packed with the image's bytes, is CURRENT.
func TestSchedulerPlatformCheckOwnLibrary(t *testing.T) {
	f := newSchedFix(t)
	write(t, filepath.Join(f.img, "usr/local/bin/libggml.so"), "lib\n", 0o644)
	write(t, filepath.Join(f.fake, "ldd"), systemLDD+"\tlibggml.so => /usr/local/bin/libggml.so (0x1)\n", 0o644)
	f.build("b", map[string]string{"llama-server": "server v1\n", "libggml.so": "lib\n"})
	f.run("llama/b")
	f.want(0, "libggml.so => /usr/local/bin/libggml.so (the program's folder: must be in the platform)", "llama/b: CURRENT", "VERDICT: CURRENT")
	f.done()
}

// TestSchedulerPlatformCheckStatic: a static llama-server (ldd: "not a
// dynamic executable", exit 1) needs no library.
func TestSchedulerPlatformCheckStatic(t *testing.T) {
	f := newSchedFix(t)
	write(t, filepath.Join(f.bin, "docker"), strings.Replace(schedDocker, `cat "$FAKE_DIR/ldd"; rc=$?`, `echo "	not a dynamic executable"; rc=1`, 1), 0o755)
	f.build("b", map[string]string{"llama-server": "server v1\n"})
	f.run("llama/b")
	f.want(0, "is static", "llama/b: CURRENT", "VERDICT: CURRENT")
	f.done()
}

// TestSchedulerPlatformCheckErrors: the check could not run, so the verdict
// is ERROR (exit 2), never CURRENT.
func TestSchedulerPlatformCheckErrors(t *testing.T) {
	t.Run("build unknown to the scheduler", func(t *testing.T) {
		f := newSchedFix(t)
		f.run("llama/missing")
		f.want(2, "/api/pool/engines/llama/missing/manifest answered 404", "VERDICT: ERROR")
		f.done()
	})
	t.Run("one build unknown among known ones", func(t *testing.T) {
		f := newSchedFix(t)
		f.build("b", map[string]string{"llama-server": "server v1\n"})
		f.run("llama/b", "llama/missing")
		f.want(2, "answered 404", "VERDICT: ERROR")
		if strings.Contains(f.out, "VERDICT: CURRENT") {
			t.Errorf("CURRENT with an unknown build:\n%s", f.out)
		}
		f.done()
	})
	t.Run("API unreachable", func(t *testing.T) {
		f := newSchedFix(t)
		dead := httptest.NewServer(http.NotFoundHandler())
		f.api = dead.URL
		dead.Close()
		f.run("llama/b")
		f.want(2, "did not answer", "VERDICT: ERROR")
		f.done()
	})
	t.Run("answer is not a manifest", func(t *testing.T) {
		f := newSchedFix(t)
		f.mu.Lock()
		f.manifests["llama/b"] = []byte(`{"error":"nope"}`)
		f.mu.Unlock()
		f.run("llama/b")
		f.want(2, "is not a valid manifest", "VERDICT: ERROR")
		f.done()
	})
	t.Run("not an http URL", func(t *testing.T) {
		f := newSchedFix(t)
		f.api = "/srv/potluck/data/engines"
		f.run("llama/b")
		f.want(2, "the scheduler URL must be http(s)", "VERDICT: ERROR")
	})
	t.Run("no image", func(t *testing.T) {
		f := newSchedFix(t)
		f.build("b", map[string]string{"llama-server": "server v1\n"})
		write(t, filepath.Join(f.fake, "no-image"), "", 0o644)
		f.run("llama/b")
		f.want(2, "no image llm-scheduler:v1", "VERDICT: ERROR")
	})
}

// TestSchedulerPlatformCheckContainers: the check removes only what it made.
// A leftover of another run id (same name form, its own label) survives a
// CURRENT run, a STALE run and a failed run; on a failure after docker create
// the run's own container is still removed.
func TestSchedulerPlatformCheckContainers(t *testing.T) {
	t.Run("CURRENT leaves another run's container", func(t *testing.T) {
		f := newSchedFix(t)
		other := f.leftover("aaaaaaaaaaaa")
		f.build("b", map[string]string{"llama-server": "server v1\n"})
		f.run("llama/b")
		f.want(0, "VERDICT: CURRENT")
		f.done()
		if got := f.containers(); len(got) != 1 || got[0] != other {
			t.Errorf("containers after the run %v, want only %s", got, other)
		}
	})
	t.Run("STALE leaves another run's container", func(t *testing.T) {
		f := newSchedFix(t)
		other := f.leftover("bbbbbbbbbbbb")
		f.build("b", map[string]string{"llama-server": "server v0\n"})
		f.run("llama/b")
		f.want(1, "VERDICT: STALE")
		f.done()
		if got := f.containers(); len(got) != 1 || got[0] != other {
			t.Errorf("containers after the run %v, want only %s", got, other)
		}
	})
	t.Run("error after create removes its own container only", func(t *testing.T) {
		f := newSchedFix(t)
		other := f.leftover("cccccccccccc")
		os.Remove(filepath.Join(f.img, "usr/local/bin/llama-server-rpc"))
		f.run("llama/b")
		f.want(2, "the image has no /usr/local/bin/llama-server-rpc", "VERDICT: ERROR")
		id := f.runID()
		if got := f.removed(); len(got) != 1 || got[0] != "plk-schedcheck-"+id+"-c" {
			t.Errorf("removed %v, want only this run's create container", got)
		}
		if got := f.containers(); len(got) != 1 || got[0] != other {
			t.Errorf("containers after the run %v, want only %s", got, other)
		}
	})
	t.Run("two runs get two run ids", func(t *testing.T) {
		f := newSchedFix(t)
		f.build("b", map[string]string{"llama-server": "server v1\n"})
		f.run("llama/b")
		first := f.runID()
		f.run("llama/b")
		if f.runID() == first {
			t.Errorf("two runs got the same run id %s", first)
		}
	})
	t.Run("TERM during ldd removes its own container", func(t *testing.T) {
		f := newSchedFix(t)
		other := f.leftover("eeeeeeeeeeee")
		f.build("b", map[string]string{"llama-server": "server v1\n"})
		abs, _ := filepath.Abs("scheduler-platform-check.sh")
		cmd := exec.Command(f.bash, abs, "llm-scheduler:v1", f.api, "llama/b")
		cmd.Env = append(os.Environ(), "PATH="+f.bin+":"+os.Getenv("PATH"), "FAKE_DIR="+f.fake, "FAKE_IMG="+f.img, "TMPDIR="+f.tmp, "FAKE_SLOW=2")
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(f.fake, "in-ldd")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				cmd.Process.Kill()
				t.Fatalf("ldd never started:\n%s", out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
		cmd.Process.Signal(syscall.SIGTERM)
		err := cmd.Wait()
		f.out = out.String()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 143 {
			t.Errorf("exit %v, want 143 (TERM)\n%s", err, f.out)
		}
		if strings.Contains(f.out, "VERDICT: CURRENT") {
			t.Errorf("a stopped run said CURRENT:\n%s", f.out)
		}
		id := f.runID()
		if got := f.removed(); len(got) != 1 || got[0] != "plk-schedcheck-"+id+"-c" {
			t.Errorf("removed %v, want only this run's create container", got)
		}
		if got := f.containers(); len(got) != 1 || got[0] != other {
			t.Errorf("containers after the run %v, want only %s", got, other)
		}
		if left, _ := os.ReadDir(f.tmp); len(left) != 0 {
			t.Errorf("work folder left: %s", left[0].Name())
		}
	})
}

// raw serves body as the manifest of llama/<b>, byte for byte.
func (f *schedFix) raw(b, body string) {
	f.mu.Lock()
	f.manifests["llama/"+b] = []byte(body)
	f.mu.Unlock()
}

// manifestWith is a manifest of llama/<b> whose scheduler platform lists
// files (each a JSON object, written as given).
func manifestWith(schema string, files ...string) string {
	return `{"schema":` + schema + `,"engine":"llama","build":"b","runtime":"program","platforms":{"scheduler-linux-x86_64":{"files":[` +
		strings.Join(files, ",") + `]}}}`
}

func fileJSON(path, sum string) string {
	return `{"path":` + jsonString(path) + `,"sha256":` + sum + `,"size":1,"mode":"0755"}`
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

// TestSchedulerPlatformCheckMalformedManifest (release review M1): a
// manifest whose shape is not exactly what the check reads is ERROR (exit
// 2), never CURRENT. On 5d70ee7 the first two cases said CURRENT with exit 0
// (jq stopped inside a process substitution whose status was never checked).
func TestSchedulerPlatformCheckMalformedManifest(t *testing.T) {
	good := `"` + sha([]byte("server v1\n")) + `"`
	wrong := `"` + sha([]byte("other\n")) + `"`
	cases := []struct {
		name, body, says string
	}{
		{"one non-string sha256 among good entries",
			manifestWith("1", fileJSON("llama-server", good), fileJSON("libggml.so", "12345"), fileJSON("libother.so", wrong)),
			"file entry without a safe string path and a 64 lower-case hex sha256"},
		{"sha256 renamed on every file",
			`{"schema":1,"platforms":{"scheduler-linux-x86_64":{"files":[{"path":"llama-server","sha":` + wrong + `}]}}}`,
			"file entry without a safe string path and a 64 lower-case hex sha256"},
		{"schema other than 1",
			manifestWith("2", fileJSON("llama-server", good)), "schema is 2, not 1"},
		{"no schema",
			`{"platforms":{"scheduler-linux-x86_64":{"files":[` + fileJSON("llama-server", good) + `]}}}`, "schema is null, not 1"},
		{"empty file list", manifestWith("1"), "lists no files"},
		{"files not an array",
			`{"schema":1,"platforms":{"scheduler-linux-x86_64":{"files":{"llama-server":` + good + `}}}}`, "files is not an array"},
		{"truncated JSON body",
			manifestWith("1", fileJSON("llama-server", good))[:60], "is not a valid manifest"},
		{"upper-case sha256",
			manifestWith("1", fileJSON("llama-server", strings.ToUpper(good))), "64 lower-case hex"},
		{"short sha256",
			manifestWith("1", fileJSON("llama-server", `"abc123"`)), "64 lower-case hex"},
		{"path with ..", manifestWith("1", fileJSON("llama-server", good), fileJSON("../../etc/passwd", wrong)), "safe string path"},
		{"path inside with ..", manifestWith("1", fileJSON("llama-server", good), fileJSON("lib/../x", wrong)), "safe string path"},
		{"absolute path", manifestWith("1", fileJSON("llama-server", good), fileJSON("/etc/passwd", wrong)), "safe string path"},
		{"path with a newline", manifestWith("1", fileJSON("llama-server", good), fileJSON("a\nb", wrong)), "safe string path"},
		{"path with a NUL", manifestWith("1", fileJSON("llama-server", good), fileJSON("a\x00b", wrong)), "safe string path"},
		{"empty path", manifestWith("1", fileJSON("llama-server", good), fileJSON("", wrong)), "safe string path"},
		{"non-string path", manifestWith("1", fileJSON("llama-server", good), `{"path":7,"sha256":`+wrong+`}`), "safe string path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newSchedFix(t)
			f.raw("b", c.body)
			f.run("llama/b")
			f.want(2, c.says, "VERDICT: ERROR")
			if strings.Contains(f.out, "CURRENT") {
				t.Errorf("a malformed manifest gave CURRENT:\n%s", f.out)
			}
			f.done()
		})
	}
}

// TestSchedulerPlatformCheckBadRefs: a ref outside the store's name rule is
// refused before any container or request.
func TestSchedulerPlatformCheckBadRefs(t *testing.T) {
	for _, ref := range []string{"llama/../../x", "llama", "Llama/b", "llama/B", "llama/b/c", "/b", "llama/", "llama/" + strings.Repeat("a", 65), "llama/-b", "llama/b c"} {
		t.Run(ref, func(t *testing.T) {
			f := newSchedFix(t)
			f.run(ref)
			f.want(2, "VERDICT: ERROR")
			if log, _ := os.ReadFile(filepath.Join(f.fake, "docker.log")); len(log) != 0 {
				t.Errorf("docker ran for a bad ref: %s", log)
			}
			if len(f.requests) != 0 {
				t.Errorf("the scheduler was asked %v for a bad ref", f.requests)
			}
		})
	}
}

// TestSchedulerPlatformCheckKeyNotInArgv: POTLUCK_KEY reaches the scheduler
// as the Authorization header, and is in no curl command line.
func TestSchedulerPlatformCheckKeyNotInArgv(t *testing.T) {
	f := newSchedFix(t)
	real, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("no curl")
	}
	// a curl shim that logs its argv, then runs the real curl
	write(t, filepath.Join(f.bin, "curl"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_DIR/curl-argv.log\"\nexec "+real+" \"$@\"\n", 0o755)
	f.build("b", map[string]string{"llama-server": "server v1\n"})
	const key = "plk_test_0123456789abcdef"
	abs, _ := filepath.Abs("scheduler-platform-check.sh")
	cmd := exec.Command(f.bash, abs, "llm-scheduler:v1", f.api, "llama/b")
	cmd.Env = append(os.Environ(), "PATH="+f.bin+":"+os.Getenv("PATH"), "FAKE_DIR="+f.fake, "FAKE_IMG="+f.img, "TMPDIR="+f.tmp, "POTLUCK_KEY="+key)
	out, err := cmd.CombinedOutput()
	f.out = string(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	f.want(0, "VERDICT: CURRENT")
	argv, _ := os.ReadFile(filepath.Join(f.fake, "curl-argv.log"))
	if len(argv) == 0 {
		t.Fatal("the curl shim was not used")
	}
	if strings.Contains(string(argv), key) {
		t.Errorf("the key is on curl's command line: %s", argv)
	}
	if strings.Contains(f.out, key) {
		t.Errorf("the key is in the output:\n%s", f.out)
	}
	f.mu.Lock()
	auths := append([]string(nil), f.auths...)
	f.mu.Unlock()
	if len(auths) != 1 || auths[0] != "Bearer "+key {
		t.Errorf("Authorization headers %q, want [Bearer <key>]", auths)
	}
	f.done()
	// a key a header cannot carry is refused before anything runs
	g := newSchedFix(t)
	cmd = exec.Command(g.bash, abs, "llm-scheduler:v1", g.api, "llama/b")
	cmd.Env = append(os.Environ(), "PATH="+g.bin+":"+os.Getenv("PATH"), "FAKE_DIR="+g.fake, "FAKE_IMG="+g.img, "TMPDIR="+g.tmp, "POTLUCK_KEY=a\nX-Evil: 1")
	out, _ = cmd.CombinedOutput()
	if !strings.Contains(string(out), "VERDICT: ERROR") || strings.Contains(string(out), "X-Evil") {
		t.Errorf("a key with a newline was not refused:\n%s", out)
	}
}

// TestReadinessStopsOnSchedulerPlatform: readiness.sh keeps the check's
// exit code. STALE (1) and ERROR (2) stop it before it makes anything.
func TestReadinessStopsOnSchedulerPlatform(t *testing.T) {
	b := findBash()
	if b == "" || runtime.GOOS == "windows" {
		t.Skip("runs on Linux under bash")
	}
	for _, c := range []struct {
		rc   int
		says string
	}{{1, "STALE"}, {2, "ERROR"}} {
		t.Run(c.says, func(t *testing.T) {
			e := newEnv(t)
			dir := t.TempDir()
			body, err := os.ReadFile("readiness.sh")
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "readiness.sh"), string(body), 0o755)
			// the check, stubbed: prints a verdict and exits with the case's code
			write(t, filepath.Join(dir, "scheduler-platform-check.sh"), "#!/bin/sh\necho \"VERDICT: "+c.says+"\"\nexit "+strconv.Itoa(c.rc)+"\n", 0o755)
			home := t.TempDir()
			e.run(filepath.Join(dir, "readiness.sh"), []string{"HOME=" + shPath(home), "SCHED_PLATFORM_BUILDS=llama/b"}, "img:1", shPath(t.TempDir()), shPath(t.TempDir()))
			if e.code != c.rc {
				t.Errorf("readiness exit %d, want %d\n%s", e.code, c.rc, e.out)
			}
			if !strings.Contains(e.out, "VERDICT: "+c.says) || !strings.Contains(e.out, "readiness: STOP") {
				t.Errorf("output:\n%s", e.out)
			}
			if log := e.log("docker.log"); len(log) != 0 {
				t.Errorf("readiness went on after the check stopped it: docker %v", log)
			}
			if es, _ := os.ReadDir(home); len(es) != 0 {
				t.Errorf("readiness made %s", es[0].Name())
			}
		})
	}
}
