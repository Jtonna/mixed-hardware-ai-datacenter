package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// A role that leaves a descendant in a new session (out of its process
// group), tries to lower its own nice value and reports its CPU set, then
// sleeps. Absolute paths: a role's environment is fixed.
const litterScript = `#!/bin/sh
/usr/bin/setsid /usr/bin/sleep 600 </dev/null >/dev/null 2>&1 &
if /usr/bin/renice -n 0 -p $$ >/dev/null 2>&1; then echo "renice: lowered"; else echo "renice: refused"; fi
echo "nice: $(cut -d' ' -f19 /proc/self/stat)"
echo "cpus: $(grep Cpus_allowed_list /proc/self/status | cut -f2)"
echo ready
exec /usr/bin/sleep 600
`

// litterStore is a store whose build toy/l1 runs litterScript.
func litterStore(t *testing.T, dir string) *enginestore.Dir {
	t.Helper()
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "l1", Platforms: map[string]map[string][]byte{
		localTestPlatform: {"bin/server": []byte(litterScript)}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(dir, "engines"))
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	return st
}

func litterSpec() agentproto.GenericSpec {
	return agentproto.GenericSpec{Engine: "toy", Build: "l1", Runtime: agentproto.RuntimeProgram, Program: "bin/server",
		HealthPath: "/health", APIKey: "k-0123456789abcdefXYZ"}
}

// startLitter starts the litter role as testRunAs and waits until it has
// reported and its descendant runs in a session of its own.
func startLitter(t *testing.T, l *LocalLaunch) (instance.Child, string) {
	t.Helper()
	ch, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 9, Profile: "p", Role: "host", Local: true, Spec: litterSpec()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ch.Stop(instance.StopKill); l.reapRoles() })
	deadline := time.Now().Add(15 * time.Second)
	for {
		tail := strings.Join(ch.Tail(20), "\n")
		ps, _ := sandboxUIDProcs(int(testRunAs.UID))
		sessions := map[int]bool{}
		for _, p := range ps {
			sessions[p.sid] = true
		}
		if strings.Contains(tail, "ready") && len(sessions) >= 2 {
			return ch, tail
		}
		if time.Now().After(deadline) {
			t.Fatalf("the role did not start its descendant: %s %q", describeProcs(ps), tail)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func newLitterLaunch(t *testing.T) *LocalLaunch {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root: run this test as root inside a container")
	}
	st := litterStore(t, openTempDir(t))
	l := newLocalLaunchIn(t, st, openTempDir(t))
	if e, ok := LocalEntry(st, localRef, localTestPlatform); ok {
		_, l.Allowed[localRef], _ = strings.Cut(e, "@")
	}
	l.RunAs = testRunAs
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	return l
}

// Hardening S3: at the scheduler's exit (Shutdown, on every exit path) the
// role's process group and what left it (a descendant in a new session)
// are killed, and no role starts afterwards.
func TestLocalLaunch_ShutdownKillsEveryRoleProcess(t *testing.T) {
	l := newLitterLaunch(t)
	startLitter(t, l)
	if err := l.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if left, _ := sandboxUIDProcs(int(testRunAs.UID)); len(left) > 0 {
		t.Fatalf("left after Shutdown: %s", describeProcs(left))
	}
	if _, err := l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 10, Profile: "p", Role: "host", Local: true, Spec: litterSpec()}); err == nil || !strings.Contains(err.Error(), "stopping") {
		t.Fatalf("a start after Shutdown: %v", err)
	}
	if err := (*LocalLaunch)(nil).Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// Hardening S3: a role runs at nice localNice, which it cannot lower, on
// the scheduler's CPUs less the first (when there are two or more).
func TestLocalLaunch_RoleCPUBound(t *testing.T) {
	l := newLitterLaunch(t)
	_, tail := startLitter(t, l)
	if !strings.Contains(tail, "nice: "+strconv.Itoa(localNice)) {
		t.Errorf("nice value: %q", tail)
	}
	if !strings.Contains(tail, "renice: refused") {
		t.Errorf("the role lowered its nice value: %q", tail)
	}
	want := localCPUs()
	if n := len(schedCPUs()); n >= 2 && (len(want) != n-1 || want[0] == schedCPUs()[0]) {
		t.Fatalf("the roles' CPUs %v of the scheduler's %v", want, schedCPUs())
	}
	if len(want) > 0 && !strings.Contains(tail, "cpus: "+cpuList(want)) {
		t.Errorf("CPU set: want %s in %q", cpuList(want), tail)
	}
}

// The helper takes a nice value and a CPU set for exec only, in range.
func TestProbeHelperSpec_NiceAndCPUs(t *testing.T) {
	ok := probeHelperSpec{V: 1, Mode: "exec", UID: 64998, GID: 64998, Limits: probeLimits{Data: 1, FSize: 1, NoFile: 1, Stack: 1, NProc: 1},
		Dir: "/", Path: "/bin/true", Nice: 10, CPUs: []int{1, 2}}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*probeHelperSpec){
		"nice 20":    func(s *probeHelperSpec) { s.Nice = 20 },
		"nice -1":    func(s *probeHelperSpec) { s.Nice = -1 },
		"cpu -1":     func(s *probeHelperSpec) { s.CPUs = []int{-1} },
		"cpu 1024":   func(s *probeHelperSpec) { s.CPUs = []int{1024} },
		"reap nice":  func(s *probeHelperSpec) { s.Mode, s.Dir, s.Path, s.CPUs = "reap", "", "", nil },
		"check cpus": func(s *probeHelperSpec) { s.Mode, s.Dir, s.Path, s.Nice = "check", "", "", 0 },
	} {
		s := ok
		mut(&s)
		if err := s.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got := cpuList([]int{0, 1, 2, 5, 7, 8}); got != "0-2,5,7-8" {
		t.Fatalf("cpuList %q", got)
	}
}

// cpuList is cpus in the kernel's list form (Cpus_allowed_list: "1-3,5").
func cpuList(cpus []int) string {
	var b strings.Builder
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(cpus[i]))
		if j > i {
			b.WriteString("-" + strconv.Itoa(cpus[j]))
		}
		i = j + 1
	}
	return b.String()
}
