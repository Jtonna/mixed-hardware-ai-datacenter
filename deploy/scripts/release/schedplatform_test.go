package releasescripts

// scheduler-platform-check.sh at each release's readiness: the real script
// under bash, with real jq and sha256sum and a fake docker whose "image" is a
// folder (docker cp copies from it, `docker run ... ldd` prints a canned
// answer), and a fake curl that serves the manifest route from a folder: the
// store is read through the API only. It reports CURRENT only when the
// platform's files equal the image's llama-server and the libraries it loads
// from its own folder.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const schedDocker = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/docker.log"
case "$1" in
	image)
		[ -f "$FAKE_DIR/no-image" ] && exit 1
		case "$*" in *RepoDigests*) echo '[]' ;; *) echo sha256:feedface ;; esac ;;
	create) echo cid1 ;;
	cp) [ "$2" = -L ] || { echo "docker cp without -L copies a symlink, not the library" >&2; exit 3; }
		src=${3#cid1:}; [ -f "$FAKE_IMG$src" ] || exit 1; cp "$FAKE_IMG$src" "$4" ;;
	run) cat "$FAKE_DIR/ldd" ;;
	rm) touch "$FAKE_DIR/removed" ;;
esac
exit 0
`

// schedCurl answers GET <url>/api/pool/engines/<engine>/<build>/manifest
// from $FAKE_DIR/api/<engine>/<build>.json (404 when absent), as curl -o file -w '%{http_code}'.
const schedCurl = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DIR/curl.log"
out=; url=
while [ $# -gt 0 ]; do
	case $1 in
		-o) out=$2; shift 2 ;;
		-w|-H) shift 2 ;;
		-*) shift ;;
		*) url=$1; shift ;;
	esac
done
case $url in
	http://sched.test/api/pool/engines/*/manifest) ;;
	*) exit 7 ;;
esac
ref=${url#http://sched.test/api/pool/engines/}; ref=${ref%/manifest}
if [ -f "$FAKE_DIR/api/$ref.json" ]; then cp "$FAKE_DIR/api/$ref.json" "$out"; printf 200
else echo '{"error":{"code":404}}' > "$out"; printf 404; fi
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
	store, tmp, out      string
	code                 int
}

func newSchedFix(t *testing.T) *schedFix {
	t.Helper()
	b := findBash()
	if b == "" || runtime.GOOS == "windows" {
		t.Skip("runs on Linux under bash (tested in a Linux container)")
	}
	for _, tool := range []string{"jq", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	d := t.TempDir()
	f := &schedFix{t: t, bash: b, bin: filepath.Join(d, "bin"), fake: filepath.Join(d, "fake"), img: filepath.Join(d, "img"),
		store: filepath.Join(d, "engines"), tmp: t.TempDir()}
	for _, p := range []string{f.bin, f.fake, f.img, f.store} {
		os.MkdirAll(p, 0o755)
	}
	write(t, filepath.Join(f.bin, "docker"), schedDocker, 0o755)
	write(t, filepath.Join(f.bin, "curl"), schedCurl, 0o755)
	write(t, filepath.Join(f.img, "usr/local/bin/llama-server-rpc"), "server v1\n", 0o755)
	write(t, filepath.Join(f.fake, "ldd"), systemLDD, 0o644)
	return f
}

// build serves the manifest of llama/<b> with the given scheduler-platform
// files (nil: no such platform). Upper-case sha256 proves the compare
// ignores case.
func (f *schedFix) build(b string, files map[string]string) {
	f.t.Helper()
	plats := map[string]any{"linux-amd64-cuda": map[string]any{"files": []any{map[string]any{"path": "llama-server", "sha256": sha([]byte("cuda")), "size": 4}}}}
	if files != nil {
		var fs []any
		for p, body := range files {
			fs = append(fs, map[string]any{"path": p, "sha256": strings.ToUpper(sha([]byte(body))), "size": len(body), "mode": "0755"})
		}
		plats["scheduler-linux-x86_64"] = map[string]any{"files": fs}
	}
	j, _ := json.Marshal(map[string]any{"schema": 1, "engine": "llama", "build": b, "runtime": "program", "platforms": plats})
	write(f.t, filepath.Join(f.fake, "api", "llama", b+".json"), string(j), 0o644)
}

func (f *schedFix) run(builds ...string) {
	f.t.Helper()
	abs, _ := filepath.Abs("scheduler-platform-check.sh")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bash, append([]string{abs, "llm-scheduler:v1", "http://sched.test/"}, builds...)...)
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
// left, and docker was only read from.
func (f *schedFix) done() {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(f.fake, "removed")); err != nil {
		f.t.Error("docker rm of the created container was not run")
	}
	if left, _ := os.ReadDir(f.tmp); len(left) != 0 {
		f.t.Errorf("work folder left: %s", left[0].Name())
	}
	log, _ := os.ReadFile(filepath.Join(f.fake, "docker.log"))
	for _, l := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		switch w := strings.Fields(l); w[0] {
		case "image", "create", "cp", "rm":
		case "run":
			if !strings.Contains(l, "--rm") || !strings.Contains(l, "--network none") || !strings.Contains(l, "ldd") || !strings.Contains(l, "env sha256:feedface -i ") {
				f.t.Errorf("docker run is not a --rm --network none ldd under env -i: %s", l)
			}
		default:
			f.t.Errorf("docker %s: the check only reads", w[0])
		}
	}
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
	f.build("b-other", nil)
	f.run("llama/b-lib1111111", "llama/b-other")
	f.want(0, "llama/b-lib1111111: CURRENT", "llama/b-other: NO scheduler-linux-x86_64 PLATFORM", "VERDICT: CURRENT",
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
	write(t, filepath.Join(f.bin, "docker"), strings.Replace(schedDocker, `run) cat "$FAKE_DIR/ldd" ;;`, `run) echo "	not a dynamic executable"; exit 1 ;;`, 1), 0o755)
	f.build("b", map[string]string{"llama-server": "server v1\n"})
	f.run("llama/b")
	f.want(0, "is static", "llama/b: CURRENT", "VERDICT: CURRENT")
	f.done()
}

func TestSchedulerPlatformCheckErrors(t *testing.T) {
	f := newSchedFix(t)
	f.run("llama/missing")
	f.want(2, "GET http://sched.test/api/pool/engines/llama/missing/manifest answered 404", "VERDICT: ERROR")
	f.done()
	g := newSchedFix(t)
	g.build("b", map[string]string{"llama-server": "server v1\n"})
	write(t, filepath.Join(g.fake, "no-image"), "", 0o644)
	g.run("llama/b")
	g.want(2, "no image llm-scheduler:v1", "VERDICT: ERROR")
}
