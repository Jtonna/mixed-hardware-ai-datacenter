package scheduler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// procField is the value of key in /proc/<pid>/<file> ("Key:\tvalue" lines),
// or the whole file when key is "".
func procField(t *testing.T, pid int, file, key string) string {
	t.Helper()
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/" + file)
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		return strings.TrimSpace(string(b))
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && k == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// procLimit is the soft limit of name ("Max core file size", ...) in
// /proc/<pid>/limits.
func procLimit(t *testing.T, pid int, name string) string {
	t.Helper()
	for _, line := range strings.Split(procField(t, pid, "limits", ""), "\n") {
		if strings.HasPrefix(line, name) {
			return strings.Fields(strings.TrimPrefix(line, name))[0]
		}
	}
	return ""
}

// stray starts a process of the roles' user outside any role's process
// group (what a role that double-forked would leave).
func stray(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: testRunAs.UID, Gid: testRunAs.GID, Groups: []uint32{}}}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	return cmd
}

// A role on the scheduler's machine starts through the probe helper's exec
// mode (R4 pre-review finding 3): no_new_privs, oom_score_adj 1000, no core
// dumps, no mlock, RLIMIT_NPROC for the roles' user; the uid is reaped when
// the launcher is prepared (what a dead scheduler left) and once its last
// role has ended (what a role left outside its process group), never while
// a role runs. Run as root in a container.
func TestLocalLaunch_HardenedAndReaped(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	st := localStoreIn(t, openTempDir(t))
	l := newLocalLaunchIn(t, st, openTempDir(t))
	l.RunAs = testRunAs
	left := stray(t)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	if alive(left.Process.Pid) {
		t.Fatal("Prepare left a process of the roles' user running")
	}
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 9, Profile: "p", Role: "host", Local: true, Spec: localSpec()})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(instance.StopKill)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := ch.WaitHealthy(ctx); err != nil {
		t.Fatalf("not ready: %v %q", err, ch.Tail(20))
	}
	pid := ch.PID()
	if uid, gid, groups := procIDs(t, pid); uid != "64998" || gid != "64998" || groups != "" {
		t.Fatalf("runs as uid %s gid %s groups %q", uid, gid, groups)
	}
	// (/proc/<pid>/exe and environ need CAP_SYS_PTRACE, which a container's
	// root lacks: the command line is readable)
	if argv0 := strings.Split(procField(t, pid, "cmdline", ""), "\x00")[0]; !strings.HasSuffix(argv0, "/bin/server") {
		t.Fatalf("the helper did not exec the program: %q", argv0)
	}
	for k, want := range map[string]string{"NoNewPrivs": "1", "CapEff": "0000000000000000", "CapPrm": "0000000000000000"} {
		if got := procField(t, pid, "status", k); got != want {
			t.Errorf("%s %q, want %q", k, got, want)
		}
	}
	if got := procField(t, pid, "oom_score_adj", ""); got != "1000" {
		t.Errorf("oom_score_adj %s", got)
	}
	for name, want := range map[string]string{"Max core file size": "0", "Max locked memory": "0", "Max processes": "4096", "Max open files": "65536"} {
		if got := procLimit(t, pid, name); got != want {
			t.Errorf("%s %s, want %s", name, got, want)
		}
	}
	// a process the role left outside its group lives while a role runs...
	escaped := stray(t)
	time.Sleep(200 * time.Millisecond)
	if !alive(escaped.Process.Pid) {
		t.Fatal("a process of the roles' user was killed while a role runs")
	}
	// ...and is gone once the last role has ended
	ch.Stop(instance.StopGraceful)
	select {
	case <-ch.Exited():
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit")
	}
	deadline := time.Now().Add(10 * time.Second)
	for alive(escaped.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("what the role left is still running after its last role ended")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// When the scheduler dies, its roles die with it (the parent-death signal
// the helper sets after the drop), even though the role is in its own
// process group. A child copy of this test binary plays the scheduler; it
// writes the role's pid and is killed with SIGKILL.
func TestLocalLaunch_RoleDiesWithScheduler(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	if out := os.Getenv("POTLUCK_LOCAL_FAKE_SCHEDULER"); out != "" {
		st := localStoreIn(t, openTempDir(t))
		l := newLocalLaunchIn(t, st, openTempDir(t))
		l.RunAs = testRunAs
		if err := l.Prepare(); err != nil {
			t.Fatal(err)
		}
		ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 11, Profile: "p", Role: "host", Local: true, Spec: localSpec()})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := ch.WaitHealthy(ctx); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(out, []byte(strconv.Itoa(ch.PID())), 0o644)
		time.Sleep(time.Minute)
		return
	}
	out := filepath.Join(t.TempDir(), "pid")
	child := exec.Command(os.Args[0], "-test.run=^TestLocalLaunch_RoleDiesWithScheduler$", "-test.count=1")
	child.Env = append(os.Environ(), "POTLUCK_LOCAL_FAKE_SCHEDULER="+out)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	var pid int
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline) && pid == 0; time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(out); err == nil && len(b) > 0 {
			pid, _ = strconv.Atoi(string(b))
		}
	}
	if pid == 0 {
		t.Fatal("the role never started")
	}
	if uid, _, _ := procIDs(t, pid); uid != "64998" {
		t.Fatalf("role runs as %s", uid)
	}
	child.Process.Signal(syscall.SIGKILL)
	child.Wait()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !alive(pid) {
			return
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("the role (pid %d) outlived the scheduler", pid)
}

// The build folder is opened to the roles' group only when a role starts
// (R4 pre-review finding 4): a plan check or a render leaves the store as
// it is, and the folder is never opened to everyone.
func TestLocalLaunch_BuildFolderOpenedOnlyAtStart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	st := localStoreIn(t, openTempDir(t))
	l := newLocalLaunchIn(t, st, openTempDir(t))
	l.RunAs = testRunAs
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	build := filepath.Join(st.Root(), "toy", "l1")
	g := localSpec()
	if err := l.Check(g); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Render(g, 5800, filepath.Join(l.KeyDir, "x.key")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(build); fi.Mode().Perm() != 0o700 || fi.Sys().(*syscall.Stat_t).Gid != 0 {
		t.Fatalf("a render changed the build folder: %v gid %d", fi.Mode().Perm(), fi.Sys().(*syscall.Stat_t).Gid)
	}
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 12, Profile: "p", Role: "host", Local: true, Spec: g})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(instance.StopKill)
	if fi, _ := os.Stat(build); fi.Mode().Perm()&0o007 != 0 || fi.Mode().Perm() != 0o750 {
		t.Fatalf("build folder %v after the start", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(build); fi.Sys().(*syscall.Stat_t).Gid != testRunAs.GID {
		t.Fatalf("build folder gid %d after the start, want the roles' group %d", fi.Sys().(*syscall.Stat_t).Gid, testRunAs.GID)
	}
}
