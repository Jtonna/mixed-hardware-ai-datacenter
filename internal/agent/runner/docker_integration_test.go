//go:build dockerit

package runner

// Integration test of the container runner against a real Docker daemon.
// Run it with `go test -tags dockerit ./internal/agent/runner/ -run DockerIT`.
//
// Environment:
//
//	PLK_DOCKER_SOCKET  daemon socket (default /var/run/docker.sock)
//	PLK_HOST           address the test reaches published ports on
//	                   (default 127.0.0.1; from a container on Docker Desktop,
//	                   host.docker.internal)
//	PLK_BIND           address the ports are published on (default 0.0.0.0)
//	PLK_MODEL_LOCAL    a folder with the file m.txt, as the test sees it
//	PLK_MODEL_DAEMON   the same folder as the daemon sees it (the bind source;
//	                   Docker Desktop from a container:
//	                   /run/desktop/mnt/host/c/...). Both are required: with
//	                   either unset the test is skipped, not failed.
//	PLK_IMAGE_TAG      small image to resolve to a digest (default busybox:1.37)
//
// Every container the test starts has a launch id that begins "plk-verify-"
// (so its name is potluck-plk-verify-...); the test removes them by name.
// An image the test had to pull is removed again by its id at the end.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/osx"
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type dockerIT struct {
	t      *testing.T
	eng    *DockerEngine
	host   string
	bind   string
	digest string // name@sha256:...
	names  []string
}

func (d *dockerIT) raw(method, path string, q url.Values, out any) int {
	d.t.Helper()
	resp, err := d.eng.do(context.Background(), method, path, q, nil)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(b, out); err != nil {
			d.t.Fatalf("%s: %v: %s", path, err, b)
		}
	}
	return resp.StatusCode
}

// inspect returns the daemon's full inspect document of a container.
func (d *dockerIT) inspect(name string) map[string]any {
	d.t.Helper()
	var m map[string]any
	if code := d.raw(http.MethodGet, "/containers/"+name+"/json", nil, &m); code != 200 {
		d.t.Fatalf("inspect %s: HTTP %d", name, code)
	}
	return m
}

func (d *dockerIT) gone(name string) bool {
	return d.raw(http.MethodGet, "/containers/"+name+"/json", nil, nil) == http.StatusNotFound
}

func (d *dockerIT) get(port int, path string) string {
	d.t.Helper()
	url := fmt.Sprintf("http://%s:%d%s", d.host, port, path)
	var last error
	for i := 0; i < 40; i++ {
		resp, err := http.Get(url)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return strings.TrimSpace(string(b))
			}
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			last = err
		}
		time.Sleep(250 * time.Millisecond)
	}
	d.t.Fatalf("GET %s: %v", url, last)
	return ""
}

func (d *dockerIT) spec(dir, id string, port int, mem int64, cmd ...string) Spec {
	unit := "potluck-launch-" + id
	d.names = append(d.names, "potluck-"+id)
	return Spec{Unit: unit, Image: d.digest, Args: cmd, Env: []string{"GREETING=hi-env"},
		LogPath: filepath.Join(dir, id+".log"), ExitPath: filepath.Join(dir, id+".exit"),
		Mounts: []Bind{{Source: envOr("PLK_MODEL_DAEMON", ""), Target: envOr("PLK_MODEL_DAEMON", "")}}, Ports: []int{port}, BindAddr: d.bind,
		MemoryLimitBytes: mem, OOMScoreAdjust: 900}
}

func TestDockerIT(t *testing.T) {
	sock := envOr("PLK_DOCKER_SOCKET", DefaultDockerSocket)
	eng := NewDockerEngine(sock)
	ctx := context.Background()
	if err := eng.Ping(ctx); err != nil {
		t.Skipf("no Docker daemon at %s: %v", sock, err)
	}
	modelLocal, modelDaemon := os.Getenv("PLK_MODEL_LOCAL"), os.Getenv("PLK_MODEL_DAEMON")
	if modelLocal == "" || modelDaemon == "" {
		t.Skip("PLK_MODEL_LOCAL and PLK_MODEL_DAEMON are not set: the model folder mount cannot be checked, so the test is skipped (see the comment at the top of this file)")
	}
	d := &dockerIT{t: t, eng: eng, host: envOr("PLK_HOST", "127.0.0.1"), bind: envOr("PLK_BIND", "0.0.0.0")}
	dir := t.TempDir()
	tag := envOr("PLK_IMAGE_TAG", "busybox:1.37")

	t.Cleanup(func() {
		for _, n := range d.names {
			d.raw(http.MethodDelete, "/containers/"+n, url.Values{"force": {"1"}}, nil)
		}
	})

	// Resolve the tag to a digest: pull by tag once, read the repo digest.
	pulledNow := false
	var img struct {
		ID          string   `json:"Id"`
		RepoDigests []string `json:"RepoDigests"`
	}
	if code := d.raw(http.MethodGet, "/images/"+tag+"/json", nil, &img); code == 404 {
		if err := eng.pull(ctx, tag); err != nil {
			t.Fatal(err)
		}
		pulledNow = true
		d.raw(http.MethodGet, "/images/"+tag+"/json", nil, &img)
	}
	if len(img.RepoDigests) == 0 {
		t.Fatalf("no repo digest for %s: %+v", tag, img)
	}
	d.digest = img.RepoDigests[0]
	t.Logf("image %s = %s (pulled now: %v)", tag, d.digest, pulledNow)
	if pulledNow {
		// Exercise the runner's own pull by digest: remove what we pulled
		// (we created it), and drop it again at the end.
		t.Cleanup(func() { d.raw(http.MethodDelete, "/images/"+img.ID, url.Values{"force": {"1"}}, nil) })
		d.raw(http.MethodDelete, "/images/"+img.ID, url.Values{"force": {"1"}}, nil)
		d.raw(http.MethodDelete, "/images/"+tag, nil, nil)
		if code := d.raw(http.MethodGet, "/images/"+d.digest+"/json", nil, nil); code != 404 {
			t.Logf("image still present after removal (HTTP %d); the pull path is not exercised", code)
		}
	}

	c1 := NewContainer(eng, false, nil)
	id := fmt.Sprintf("plk-verify-%d", time.Now().UnixNano()%1e9)

	t.Run("tag refused", func(t *testing.T) {
		s := d.spec(dir, id+"-tag", 50150, 64<<20, "true")
		s.Image = tag
		if _, err := c1.Start(ctx, s); err == nil || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("got %v", err)
		}
		if !d.gone("potluck-" + id + "-tag") {
			t.Fatal("a container was created for a tag")
		}
	})

	const mem = 96 << 20
	port := 50151
	script := `echo "log line from container: greeting=$GREETING arg=$1"
mkdir -p /www
echo ok > /www/health
echo "$GREETING" > /www/env
echo "$1" > /www/arg
cat ` + modelDaemon + `/m.txt > /www/model
if echo x > ` + modelDaemon + `/w 2>/dev/null; then echo writable > /www/ro; else echo readonly > /www/ro; fi
exec httpd -f -p ` + fmt.Sprint(port) + ` -h /www`
	var p1 Proc
	t.Run("start by digest", func(t *testing.T) {
		s := d.spec(dir, id, port, mem, "sh", "-c", script, "sh", "arg-one")
		var err error
		p1, err = c1.Start(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		in := d.inspect("potluck-" + id)
		cfg := in["Config"].(map[string]any)
		hc := in["HostConfig"].(map[string]any)
		if lbl := cfg["Labels"].(map[string]any)[LabelUnit]; lbl != "potluck-launch-"+id {
			t.Fatalf("label %v", lbl)
		}
		if in["Name"] != "/potluck-"+id {
			t.Fatalf("name %v", in["Name"])
		}
		if hc["Memory"].(float64) != mem || hc["MemorySwap"].(float64) != mem {
			t.Fatalf("memory %v swap %v", hc["Memory"], hc["MemorySwap"])
		}
		if hc["OomScoreAdj"].(float64) != 900 {
			t.Fatalf("oom_score_adj %v", hc["OomScoreAdj"])
		}
		if hc["Init"] != true {
			t.Fatalf("init %v", hc["Init"])
		}
		pb := hc["PortBindings"].(map[string]any)[fmt.Sprintf("%d/tcp", port)].([]any)[0].(map[string]any)
		if pb["HostPort"] != fmt.Sprint(port) || pb["HostIp"] != d.bind {
			t.Fatalf("port binding %v", pb)
		}
		if env := fmt.Sprint(cfg["Env"]); !strings.Contains(env, "GREETING=hi-env") {
			t.Fatalf("env %v", env)
		}
		mounted := false
		for _, m := range in["Mounts"].([]any) {
			mm := m.(map[string]any)
			if mm["Destination"] == modelDaemon {
				mounted = true
				if mm["RW"] != false {
					t.Fatalf("model mount is writable: %v", mm)
				}
			}
		}
		if !mounted {
			t.Fatalf("model mount missing: %v", in["Mounts"])
		}
		if hc["DeviceRequests"] != nil {
			t.Fatalf("device requests on a non-GPU launch: %v", hc["DeviceRequests"])
		}
	})
	if p1 == nil {
		t.FailNow()
	}

	t.Run("reachable, env, args, read-only mount", func(t *testing.T) {
		if got := d.get(port, "/health"); got != "ok" {
			t.Fatal(got)
		}
		if got := d.get(port, "/env"); got != "hi-env" {
			t.Fatalf("env: %q", got)
		}
		if got := d.get(port, "/arg"); got != "arg-one" {
			t.Fatalf("arg: %q", got)
		}
		want, _ := os.ReadFile(filepath.Join(modelLocal, "m.txt"))
		if got := d.get(port, "/model"); got != strings.TrimSpace(string(want)) {
			t.Fatalf("model file: %q want %q", got, want)
		}
		if got := d.get(port, "/ro"); got != "readonly" {
			t.Fatalf("mount: %q", got)
		}
		if _, err := os.Stat(filepath.Join(modelLocal, "w")); err == nil {
			t.Fatal("the container wrote into the model folder")
		}
	})

	t.Run("logs relayed", func(t *testing.T) {
		deadline := time.Now().Add(10 * time.Second)
		for {
			b, _ := os.ReadFile(filepath.Join(dir, id+".log"))
			if strings.Contains(string(b), "log line from container: greeting=hi-env arg=arg-one") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("log: %q", b)
			}
			time.Sleep(200 * time.Millisecond)
		}
	})

	t.Run("list and adopt after a restart, stop = gone", func(t *testing.T) {
		// Same daemon, a new runner object: the agent after a restart.
		c2 := NewContainer(eng, false, nil)
		units, err := c2.List(ctx, "potluck-launch-plk-verify-")
		if err != nil || !contains(units, "potluck-launch-"+id) {
			t.Fatalf("list: %v %v", units, err)
		}
		logAfter := filepath.Join(dir, id+"-after.log")
		c2.SetAdoptLog("potluck-launch-"+id, logAfter)
		p2, err := c2.Adopt(ctx, "potluck-launch-"+id, filepath.Join(dir, id+"-adopt.exit"))
		if err != nil || p2 == nil {
			t.Fatalf("adopt: %v %v", p2, err)
		}
		if p2.PID() == 0 {
			t.Fatal("adopted without a pid")
		}
		if err := c2.Stop(ctx, "potluck-launch-"+id); err != nil {
			t.Fatal(err)
		}
		if !d.gone("potluck-" + id) {
			t.Fatal("container still exists after Stop")
		}
		select {
		case <-p2.Done():
		case <-time.After(15 * time.Second):
			t.Fatal("adopted proc not done after stop")
		}
		select {
		case <-p1.Done():
		case <-time.After(15 * time.Second):
			t.Fatal("first runner's proc not done after stop")
		}
		if ex := p2.Exit(); !ex.Known || ex.Code != 137 {
			t.Fatalf("exit after stop: %+v", ex)
		}
		units, _ = c2.List(ctx, "potluck-launch-plk-verify-")
		if contains(units, "potluck-launch-"+id) {
			t.Fatal("listed after stop")
		}
	})

	t.Run("self exit reports its code", func(t *testing.T) {
		sid := id + "-exit"
		p, err := c1.Start(ctx, d.spec(dir, sid, 50152, 64<<20, "sh", "-c", "echo bye; exit 7"))
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.Done():
		case <-time.After(20 * time.Second):
			t.Fatal("no exit")
		}
		if ex := p.Exit(); !ex.Known || ex.Code != 7 || ex.OOM {
			t.Fatalf("%+v", ex)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, sid+".exit")); strings.TrimSpace(string(b)) != "exited 7" {
			t.Fatalf("exit file %q", b)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, sid+".log")); !strings.Contains(string(b), "bye") {
			t.Fatalf("log %q", b)
		}
		if !d.gone("potluck-" + sid) {
			t.Fatal("exited container not removed")
		}
	})

	t.Run("oom kill reported", func(t *testing.T) {
		sid := id + "-oom"
		// 300 MB held in a shell variable against a 48 MiB limit.
		p, err := c1.Start(ctx, d.spec(dir, sid, 50153, 48<<20, "sh", "-c",
			`x=$(head -c 300000000 /dev/zero | tr '\0' a); echo survived; sleep 30`))
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.Done():
		case <-time.After(60 * time.Second):
			t.Fatal("no exit")
		}
		ex := p.Exit()
		if !ex.OOM || ex.Code != 137 {
			t.Fatalf("%+v", ex)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, sid+".log")); strings.Contains(string(b), "survived") {
			t.Fatal("the process was not killed")
		}
	})

	t.Run("signal ladder on a live container", func(t *testing.T) {
		sid := id + "-term"
		p, err := c1.Start(ctx, d.spec(dir, sid, 50154, 64<<20, "sleep", "300"))
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Signal(osx.SigTerm); err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.Done():
		case <-time.After(20 * time.Second):
			t.Fatal("TERM did not end it")
		}
		if ex := p.Exit(); !ex.Known || ex.Signal != "TERM" {
			t.Fatalf("%+v", ex)
		}
		if !d.gone("potluck-" + sid) {
			t.Fatal("not removed")
		}
	})

}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
