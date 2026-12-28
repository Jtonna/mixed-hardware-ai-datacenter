//go:build linux

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests need real Linux. The ones about the uid drop need root (run
// them in a container: see docs/script-profiles.md "Threat model"); the
// others run as any user, in the limits-only development mode.

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: the probe sandbox switches the tool to an unprivileged uid only when the scheduler runs as root; run this test as root inside a container")
	}
}

// probeJSON runs the probe tool with args and decodes its JSON answer.
func probeJSON(t *testing.T, h *probeHost, args ...string) (map[string]any, error) {
	t.Helper()
	out, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), args)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return m, nil
}

func limitOf(t *testing.T, m map[string]any, name string) [2]uint64 {
	t.Helper()
	l, ok := m["limits"].(map[string]any)[name].([]any)
	if !ok || len(l) != 2 {
		t.Fatalf("limit %s missing: %v", name, m["limits"])
	}
	return [2]uint64{uint64(l[0].(float64)), uint64(l[1].(float64))}
}

// The tool runs as 64999:64999 (the default) with no supplementary groups, no
// capabilities, no way back to uid 0, no_new_privs, SIGKILL as its
// parent-death signal (set again after the drop), as the leader of its own
// process group, and with every limit's soft and hard values alike.
func TestProbeSandbox_IdentityAndLimits(t *testing.T) {
	_, h := probeStore(t, nil, nil)
	m, err := probeJSON(t, h, "id")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tool identity: %v", m)
	st := m["status"].(map[string]any)
	if st["NoNewPrivs"] != "1" {
		t.Errorf("no_new_privs %v", st["NoNewPrivs"])
	}
	if m["pid"] != m["pgid"] {
		t.Errorf("not its own process group leader: pid %v pgid %v", m["pid"], m["pgid"])
	}
	if m["pdeathsig"] != float64(syscall.SIGKILL) {
		t.Errorf("parent-death signal %v", m["pdeathsig"])
	}
	want := map[string]uint64{"data": DefaultProbeMemoryMiB << 20, "fsize": probeFileSizeMiB << 20, "nproc": probeProcesses,
		"nofile": probeOpenFiles, "stack": probeStackMiB << 20, "core": 0, "memlock": 0, "msgqueue": 0}
	if os.Geteuid() != 0 {
		delete(want, "nproc") // limits-only mode leaves it: it would count the user's every process
	}
	for name, v := range want {
		if l := limitOf(t, m, name); l[0] != v || l[1] != v {
			t.Errorf("limit %s is %v, want %d soft and hard", name, l, v)
		}
	}
	if os.Geteuid() != 0 {
		t.Logf("not root: limits-only mode, the uid drop is not tested here")
		return
	}
	for _, k := range []string{"uid", "euid", "gid", "egid"} {
		if m[k] != float64(DefaultProbeUID) {
			t.Errorf("%s %v, want %d", k, m[k], DefaultProbeUID)
		}
	}
	if g, _ := m["groups"].([]any); len(g) != 0 {
		t.Errorf("supplementary groups %v", g)
	}
	for _, k := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if strings.Trim(st[k].(string), "0") != "" {
			t.Errorf("%s %v", k, st[k])
		}
	}
	if m["setuid0"] == "<nil>" {
		t.Errorf("the tool could take uid 0 back")
	}
	if m["oom_score_adj"] != "1000" || m["child_oom_score_adj"] != "1000" {
		t.Errorf("oom_score_adj %v, its child's %v: want 1000 after the drop and in children", m["oom_score_adj"], m["child_oom_score_adj"])
	}
}

// As the sandbox uid the tool cannot write into a root-owned folder (the
// models folder here), can write in its own working folder, and cannot
// write a file larger than RLIMIT_FSIZE.
func TestProbeSandbox_Writes(t *testing.T) {
	requireRoot(t)
	_, h := probeStore(t, nil, nil)
	models := filepath.Dir(mustPath(t, h, "w.bin"))
	m, err := probeJSON(t, h, "write", filepath.Join(models, "planted"))
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := m["err"].(string); !strings.Contains(e, "permission denied") {
		t.Errorf("write into the models folder: %v", m)
	}
	if _, err := os.Stat(filepath.Join(models, "planted")); err == nil {
		t.Errorf("the tool planted a file in the models folder")
	}
	m, err = probeJSON(t, h, "write", "own")
	if err != nil || m["err"] != nil {
		t.Errorf("write in the working folder: %v %v", m, err)
	}
	m, err = probeJSON(t, h, "bigfile", strconv.Itoa(2*probeFileSizeMiB))
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := m["err"].(string); !strings.Contains(e, "file too large") || m["written"] != float64(probeFileSizeMiB<<20) {
		t.Errorf("a file past RLIMIT_FSIZE: %v", m)
	}
}

func mustPath(t *testing.T, h *probeHost, rel string) string {
	p, ok := h.deps.FilePath(rel)
	if !ok {
		t.Fatalf("no %s", rel)
	}
	return p
}

// Probe is refused, naming the path, when the sandbox uid could write to a
// protected folder or anything in it; after the fix it runs again (once
// the cached check is old).
func TestProbeSandbox_RefusesWritableProtectedPaths(t *testing.T) {
	requireRoot(t)
	_, h := probeStore(t, nil, nil)
	now := time.Now()
	h.clock = func() time.Time { return now }
	models := filepath.Dir(mustPath(t, h, "w.bin"))
	if _, err := probeJSON(t, h, "id"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		mode os.FileMode
	}{{filepath.Join(models, "w.bin"), 0o666}, {models, 0o777}} {
		os.Chmod(tc.path, tc.mode)
		now = now.Add(probeCheckEvery)
		_, err := probeJSON(t, h, "id")
		if err == nil || !strings.Contains(err.Error(), "probe refused") || !strings.Contains(err.Error(), tc.path) {
			t.Errorf("%s mode %o: %v", tc.path, tc.mode, err)
		}
		os.Chmod(models, 0o755)
		os.Chmod(filepath.Join(models, "w.bin"), 0o644)
		if _, err := probeJSON(t, h, "id"); err == nil {
			t.Errorf("the refusal was not kept until the next check")
		}
		now = now.Add(probeCheckEvery)
		if _, err := probeJSON(t, h, "id"); err != nil {
			t.Errorf("after the fix: %v", err)
		}
	}
}

// RLIMIT_DATA caps private writable memory and leaves read-only maps of
// big files alone: a read-only map of a file four times the cap works;
// private anonymous memory, the Go heap and a private writable map of the
// same file past the cap fail; mlock is refused (RLIMIT_MEMLOCK 0). A
// shared anonymous map is NOT counted by RLIMIT_DATA: this test pins that
// documented gap so a change in it is noticed.
func TestProbeSandbox_MemoryCap(t *testing.T) {
	skipUnderRace(t)
	_, h := probeStore(t, nil, nil)
	const capMiB = 256
	h.deps.Sandbox.MemoryMiB = capMiB
	models := filepath.Dir(mustPath(t, h, "w.bin"))
	big := filepath.Join(models, "big.gguf")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(4 * capMiB << 20) // sparse
	f.Close()
	os.Chmod(big, 0o644)

	run := func(args ...string) map[string]any {
		m, err := probeJSON(t, h, args...)
		if err != nil {
			return map[string]any{"probe_err": err.Error()}
		}
		return m
	}
	if m := run("mapro", big); m["mapped"] != float64(4*capMiB<<20) {
		t.Errorf("read-only map of a file 4x the cap: %v", m)
	}
	if m := run("anon", "64"); m["touched"] != float64(64<<20) {
		t.Errorf("64 MiB of private memory under a %d MiB cap: %v", capMiB, m)
	}
	if m := run("anon", strconv.Itoa(2*capMiB)); !strings.Contains(fmt.Sprint(m["err"]), "cannot allocate memory") {
		t.Errorf("private anonymous memory past the cap: %v", m)
	}
	if m := run("heap", strconv.Itoa(2*capMiB)); m["probe_err"] == nil {
		t.Errorf("Go heap past the cap: %v", m)
	} else {
		t.Logf("Go heap past the cap: %.200s", m["probe_err"])
	}
	if m := run("privw", big); !strings.Contains(fmt.Sprint(m["err"]), "cannot allocate memory") {
		t.Errorf("private writable map of a file past the cap: %v", m)
	}
	if m := run("mlock", big); m["err"] == nil {
		t.Errorf("mlock of a model page: %v", m)
	} else {
		t.Logf("mlock: %v", m["err"])
	}
	if m := run("shanon", strconv.Itoa(2*capMiB)); m["touched"] != float64(2*capMiB<<20) {
		t.Errorf("shared anonymous memory past the cap: %v (the documented gap changed: update docs/script-profiles.md)", m)
	} else {
		t.Logf("shared anonymous memory past RLIMIT_DATA works, as documented: %v", m)
	}
}

// A descendant that leaves the tool's process group (setsid) and keeps its
// stdout open does not hold the probe: Wait gives up on the pipe after
// probeWaitDelay and the probe fails. As root it started after the probe's
// baseline, so it is the probe's: it is killed, and the next probe runs.
func TestProbeSandbox_EscapedDescendant(t *testing.T) {
	_, h := probeStore(t, nil, nil)
	start := time.Now()
	_, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"setsid"})
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "left a process holding its output") {
		t.Fatalf("setsid descendant: %v", err)
	}
	if took > probeWaitDelay+5*time.Second {
		t.Fatalf("probe held for %s", took)
	}
	select {
	case probeSem <- struct{}{}:
		<-probeSem
	default:
		t.Fatal("the probe slot was not released")
	}
	if os.Geteuid() != 0 {
		t.Log("not root: the descendant is not reaped here (no sandbox uid)")
		return
	}
	if left := uidProcesses(DefaultProbeUID); len(left) > 0 {
		t.Fatalf("processes of the sandbox uid left: %v", left)
	}
	if _, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"echo"}); err != nil {
		t.Fatalf("the next probe: %v", err)
	}
}

// A process of the sandbox uid that is not ours (started outside the
// scheduler before the probe) refuses probe before it runs, naming its pid
// and command, and is never killed; at the reap, one that started before
// the probe's baseline makes the reap kill and remove nothing.
func TestProbeSandbox_StrangerOfTheUID(t *testing.T) {
	requireRoot(t)
	_, h := probeStore(t, nil, nil)
	s1 := exec.Command("/bin/sleep", "60")
	s1.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Credential: &syscall.Credential{Uid: DefaultProbeUID, Gid: DefaultProbeGID}}
	if err := s1.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s1.Process.Kill(); s1.Wait() })
	_, err := h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"echo"})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d (/bin/sleep 60)", s1.Process.Pid)) {
		t.Fatalf("stranger before the probe: %v", err)
	}
	st, err := procStartTicks(s1.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	litter := filepath.Join("/tmp", "stranger-keep")
	os.WriteFile(litter, []byte("x"), 0o644)
	os.Chown(litter, DefaultProbeUID, DefaultProbeGID)
	defer os.Remove(litter)
	err = h.reapSandboxUID(h.deps.Sandbox.withDefaults(), st+1) // a probe that began after it
	if err == nil || !strings.Contains(err.Error(), "started before this probe") || !strings.Contains(err.Error(), fmt.Sprint(s1.Process.Pid)) {
		t.Fatalf("reap with a stranger: %v", err)
	}
	if !alive(s1.Process.Pid) {
		t.Fatal("the stranger was killed")
	}
	if _, err := os.Lstat(litter); err != nil {
		t.Fatal("files were removed with a stranger running")
	}
}

// What the tool leaves in /tmp, /var/tmp and /dev/shm is removed after the
// probe: its files, folders and links (not the links' targets).
func TestProbeSandbox_LeftoversRemoved(t *testing.T) {
	requireRoot(t)
	_, h := probeStore(t, nil, nil)
	name := fmt.Sprintf("probe-litter-%d", os.Getpid())
	m, err := probeJSON(t, h, "litter", name)
	if err != nil || m["err"] != nil {
		t.Fatalf("litter: %v %v", m, err)
	}
	for _, d := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		for _, p := range []string{filepath.Join(d, name), filepath.Join(d, name+".file")} {
			if _, err := os.Lstat(p); err == nil {
				t.Errorf("%s left behind", p)
				os.RemoveAll(p)
			}
		}
	}
	if _, err := os.Lstat("/tmp/" + name + ".link"); err == nil {
		t.Error("the link was left behind")
	}
	if _, err := os.Stat("/etc/passwd"); err != nil {
		t.Fatalf("the link's target went: %v", err)
	}
}

// cleanUIDFiles removes only what the uid owns: another owner's file in a
// folder of the uid stays, and so does that folder; a link of the uid is
// removed, never its target.
func TestCleanUIDFiles_OnlyTheUIDs(t *testing.T) {
	requireRoot(t)
	root, err := os.MkdirTemp("", "clean-uid-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	uid := DefaultProbeUID
	mk := func(p string, dir bool, owner int) {
		if dir {
			os.Mkdir(p, 0o777)
		} else {
			os.WriteFile(p, []byte("x"), 0o644)
		}
		os.Lchown(p, owner, owner)
	}
	target := filepath.Join(root, "root-target")
	mk(target, false, 0)
	mk(filepath.Join(root, "mine"), true, uid)
	mk(filepath.Join(root, "mine", "f"), false, uid)
	mk(filepath.Join(root, "mixed"), true, uid)
	mk(filepath.Join(root, "mixed", "roots"), false, 0)
	mk(filepath.Join(root, "mixed", "f"), false, uid)
	link := filepath.Join(root, "link")
	os.Symlink(target, link)
	os.Lchown(link, uid, uid)
	n, err := cleanUIDFiles(uid, root)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"mine": false, "mine/f": false, "mixed": true, "mixed/roots": true, "mixed/f": false, "link": false, "root-target": true} {
		_, err := os.Lstat(filepath.Join(root, p))
		if (err == nil) != want {
			t.Errorf("%s: exists %v, want %v", p, err == nil, want)
		}
	}
	if n != 4 {
		t.Errorf("removed %d, want 4", n)
	}
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return
		}
	}
	t.Fatalf("pid %d still alive", pid)
}

// uidProcesses lists the pids whose real uid is uid (zombies excluded).
func uidProcesses(uid int) []int {
	var out []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		var state string
		var ruid = -1
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "State:"); ok {
				state = strings.TrimSpace(v)
			}
			if v, ok := strings.CutPrefix(line, "Uid:"); ok {
				if f := strings.Fields(v); len(f) > 0 {
					ruid, _ = strconv.Atoi(f[0])
				}
			}
		}
		if ruid == uid && !strings.HasPrefix(state, "Z") {
			out = append(out, pid)
		}
	}
	return out
}

// When the scheduler dies, the tool dies with it (the parent-death signal,
// set again by the helper after the drop). A child copy of this test
// binary plays the scheduler; it is killed with SIGKILL mid-probe.
func TestProbeSandbox_DiesWithScheduler(t *testing.T) {
	if dir := os.Getenv("POTLUCK_PROBE_FAKE_SCHEDULER"); dir != "" {
		_, h := probeStore(t, nil, nil)
		h.deps.ProbeTimeout = time.Minute
		h.Probe(context.Background(), "toy", "p1", probeToolName(), []string{"pidsleep", filepath.Join(dir, "pid")})
		return
	}
	dir, err := os.MkdirTemp("", "probe-pid-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o777) // the tool writes its pid here as the sandbox uid
	child := exec.Command(os.Args[0], "-test.run=^TestProbeSandbox_DiesWithScheduler$", "-test.count=1")
	child.Env = append(os.Environ(), "POTLUCK_PROBE_FAKE_SCHEDULER="+dir)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	var pid int
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil && len(b) > 0 {
			pid, _ = strconv.Atoi(string(b))
			break
		}
	}
	if pid == 0 {
		t.Fatal("the tool never started")
	}
	child.Process.Signal(syscall.SIGKILL)
	child.Wait()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !alive(pid) {
			return
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("the tool (pid %d) outlived the scheduler", pid)
}

// alive: the process exists and is not a zombie.
func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

// The helper refuses to run unless started as the scheduler starts it: its
// spec on a pipe at fd 3, from its parent, as the leader of its own group,
// and (as root) with a uid to drop to.
func TestProbeHelper_RefusesOtherInvocations(t *testing.T) {
	run := func(spec *probeHelperSpec, setpgid bool, extra ...string) string {
		cmd := exec.Command(os.Args[0], append([]string{ProbeHelperArg}, extra...)...)
		if spec != nil {
			r, w, _ := os.Pipe()
			b, _ := json.Marshal(spec)
			go func() { w.Write(b); w.Close() }()
			cmd.ExtraFiles = []*os.File{r}
			defer r.Close()
		}
		if setpgid {
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		}
		out, err := cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != probeHelperExit {
			t.Errorf("helper exit %v: %s", err, out)
		}
		return string(out)
	}
	good := func() *probeHelperSpec {
		s := ProbeSandbox{}.withDefaults().helperSpec("exec", probeSandboxed)
		s.Path, s.Dir = "/bin/true", "/"
		if os.Geteuid() != 0 {
			s.UID, s.GID = -1, -1
		}
		return &s
	}
	for _, tc := range []struct {
		name    string
		spec    func() *probeHelperSpec
		setpgid bool
		extra   []string
		want    string
	}{
		{"no spec", func() *probeHelperSpec { return nil }, true, nil, "not a pipe"},
		{"extra argument", good, true, []string{"x"}, "exactly one argument"},
		{"other parent", func() *probeHelperSpec { s := good(); s.Parent = 1; return s }, true, nil, "not by the scheduler"},
		{"no own group", good, false, nil, "process group"},
		{"bad mode", func() *probeHelperSpec { s := good(); s.Mode = "shell"; return s }, true, nil, "mode"},
		{"relative path", func() *probeHelperSpec { s := good(); s.Path = "true"; return s }, true, nil, "clean absolute"},
		{"limit zero", func() *probeHelperSpec { s := good(); s.Limits.Data = 0; return s }, true, nil, "limits"},
		{"uid 0", func() *probeHelperSpec { s := good(); s.UID, s.GID = 0, 0; return s }, true, nil, "both above 0"},
		{"root without drop", func() *probeHelperSpec { s := good(); s.UID, s.GID = -1, -1; return s }, true, nil, "runs as root"},
	} {
		if tc.name == "root without drop" && os.Geteuid() != 0 {
			continue
		}
		if out := run(tc.spec(), tc.setpgid, tc.extra...); !strings.Contains(out, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, out, tc.want)
		}
	}
}

// Whether an unprivileged user and mount namespace can be made from inside
// the sandbox (informational: the sandbox does not use one).
func TestProbeSandbox_UserNamespaceInfo(t *testing.T) {
	_, h := probeStore(t, nil, nil)
	m, err := probeJSON(t, h, "unshare")
	t.Logf("unshare(CLONE_NEWUSER|CLONE_NEWNS) inside the sandbox: %v %v", m, err)
}

// oom_score_adj 1000 is set by the helper without CAP_SYS_RESOURCE (the
// container has none), so the kernel keeps the floor the scheduler had:
// the tool can lower its own score back down to that floor, never below.
// The floor here is the scheduler's own oom_score_adj (the container's).
func TestProbeSandbox_OOMFloor(t *testing.T) {
	requireRoot(t)
	_, h := probeStore(t, nil, nil)
	m, err := probeJSON(t, h, "oomfloor")
	if err != nil {
		t.Fatal(err)
	}
	own, _ := os.ReadFile("/proc/self/oom_score_adj")
	ownAdj, _ := strconv.Atoi(strings.TrimSpace(string(own)))
	t.Logf("the tool lowered its oom_score_adj from 1000 to %v; the scheduler's own is %d", m["lowest"], ownAdj)
	if m["lowest"] != float64(ownAdj) {
		t.Errorf("floor %v, want the scheduler's %d", m["lowest"], ownAdj)
	}
}
