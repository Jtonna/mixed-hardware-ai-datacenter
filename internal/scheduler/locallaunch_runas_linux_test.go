package scheduler

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// The roles' own user (LocalLaunch.RunAs): a uid and gid apart from the
// probe sandbox's, which must be free of processes before every probe.
var testRunAs = &instance.Credential{UID: DefaultLocalUID, GID: DefaultLocalUID}

// openTempDir is a t.TempDir that other users may traverse, as the
// scheduler's data and models folders are (t.TempDir makes 0700 folders).
func openTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	for _, p := range []string{filepath.Dir(d), d} {
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// procIDs is the real uid, gid and supplementary groups of pid.
func procIDs(t *testing.T, pid int) (uid, gid, groups string) {
	t.Helper()
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), ":")
		switch k {
		case "Uid":
			uid = strings.Fields(v)[0]
		case "Gid":
			gid = strings.Fields(v)[0]
		case "Groups":
			groups = strings.TrimSpace(v)
		}
	}
	return
}

// A role on the scheduler's machine runs as RunAs, not as the scheduler's
// root: its key file is its own (0600) in a folder it can only traverse,
// it reads the store's program and the models folder, it serves with the
// key, and its key file goes when it ends. Run as root in a container, as
// the probe sandbox tests are.
func TestLocalLaunch_RunAsUnprivileged(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	st := localStoreIn(t, openTempDir(t))
	l := newLocalLaunchIn(t, st, openTempDir(t))
	l.RunAs = testRunAs
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(l.KeyDir); fi.Mode().Perm() != 0o711 {
		t.Fatalf("key folder mode %v", fi.Mode().Perm())
	}
	build := filepath.Join(st.Root(), "toy", "l1")
	if fi, _ := os.Stat(build); fi.Mode().Perm() != 0o700 {
		t.Fatalf("the store's build folder is %v (the store makes it 0700)", fi.Mode().Perm())
	}
	g := localSpec()
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 7, Profile: "p", Role: "host", Local: true, Spec: g})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(instance.StopKill)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := ch.WaitHealthy(ctx); err != nil {
		t.Fatalf("not ready as uid %d: %v %q", testRunAs.UID, err, ch.Tail(20))
	}
	if uid, gid, groups := procIDs(t, ch.PID()); uid != "64998" || gid != "64998" || groups != "" {
		t.Fatalf("runs as uid %s gid %s groups %q", uid, gid, groups)
	}
	if fi, _ := os.Stat(build); fi.Mode().Perm() != 0o750 || fi.Sys().(*syscall.Stat_t).Gid != 64998 || fileUID(fi) != 0 {
		t.Fatalf("build folder %v gid %d after the start, want root:64998 0750 (the roles' group may read and search, others nothing)", fi.Mode().Perm(), fi.Sys().(*syscall.Stat_t).Gid)
	}
	kf := filepath.Join(l.KeyDir, "7-host.key")
	fi, err := os.Stat(kf)
	if err != nil || fi.Mode().Perm() != 0o600 || fileUID(fi) != 64998 {
		t.Fatalf("key file %v %v", fi, err)
	}
	ch.Stop(instance.StopGraceful)
	select {
	case <-ch.Exited():
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit")
	}
	if _, err := os.Stat(kf); !os.IsNotExist(err) {
		t.Fatalf("key file still there: %v", err)
	}
}

// The trial with a real llama-server (item 3 of the R4 security review):
// the files of POTLUCK_REAL_LLAMA_DIR (llama-server and its libraries)
// packaged as an engine build for the scheduler's platform, the model
// POTLUCK_REAL_LLAMA_MODEL, the role run as RunAs. It must start, answer
// /health only with the key, and complete a prompt. Skipped without them.
func TestLocalLaunch_RealLlamaServerRunAs(t *testing.T) {
	dir, model := os.Getenv("POTLUCK_REAL_LLAMA_DIR"), os.Getenv("POTLUCK_REAL_LLAMA_MODEL")
	if dir == "" || model == "" || os.Geteuid() != 0 {
		t.Skip("needs POTLUCK_REAL_LLAMA_DIR, POTLUCK_REAL_LLAMA_MODEL and root (a container)")
	}
	files := map[string][]byte{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) // links followed: the package holds copies
		if err != nil {
			continue
		}
		files["bin/"+e.Name()] = b
	}
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: "real", Platforms: map[string]map[string][]byte{localTestPlatform: files}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(openTempDir(t), "engines"))
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	l := newLocalLaunchIn(t, st, openTempDir(t))
	l.Allowed = map[enginestore.Ref]string{ref: localPin(t, st, ref)}
	mb, err := os.ReadFile(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.ModelsDir, "m.gguf"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
	l.RunAs = testRunAs
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	g := agentproto.GenericSpec{Engine: "llama", Build: "real", Runtime: agentproto.RuntimeProgram, Program: "bin/llama-server",
		Args:       []string{"--host", "{bind}", "--port", "{port}", "-m", "{file:m.gguf}", "--api-key-file", "{keyfile}", "-c", "256", "-t", "2"},
		HealthPath: "/health", APIKey: "k-0123456789abcdefXYZ"}
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 1, Profile: "real", Role: "host", Local: true, Spec: g})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(instance.StopKill)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := ch.WaitHealthy(ctx); err != nil {
		t.Fatalf("llama-server as uid %d not ready: %v\n%s", testRunAs.UID, err, strings.Join(ch.Tail(60), "\n"))
	}
	if uid, gid, _ := procIDs(t, ch.PID()); uid != "64998" || gid != "64998" {
		t.Fatalf("runs as uid %s gid %s", uid, gid)
	}
	base := "http://127.0.0.1:" + strconv.Itoa(ch.Port())
	if r, err := http.Get(base + "/v1/models"); err != nil || r.StatusCode != 401 {
		t.Fatalf("without the key: %v %v", r, err)
	}
	req, _ := http.NewRequest("POST", base+"/completion", strings.NewReader(`{"prompt":"Once upon a time","n_predict":8}`))
	req.Header.Set("Authorization", "Bearer "+g.APIKey)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || !strings.Contains(string(body), `"content"`) {
		t.Fatalf("completion %d %s", r.StatusCode, body)
	}
	t.Logf("llama-server served as uid %s: %.200s", "64998", body)
	t.Logf("its output:\n%s", strings.Join(ch.Tail(40), "\n"))
}

func fileUID(fi os.FileInfo) uint32 { return fi.Sys().(*syscall.Stat_t).Uid }
