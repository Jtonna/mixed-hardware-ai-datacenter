package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// The scheduler's reading of its own machine carries its container's
// cgroup figures, from a fake cgroup root (hardening S1).
func TestLocalMemContainer_FakeCgroupRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroups are Linux only")
	}
	root := t.TempDir()
	for n, v := range map[string]string{"cgroup.controllers": "memory\n", "memory.max": "8589934592\n", "memory.current": "3221225472\n",
		"memory.stat": "inactive_file 1073741824\n"} {
		os.WriteFile(filepath.Join(root, n), []byte(v), 0o644)
	}
	self := filepath.Join(t.TempDir(), "cgroup")
	os.WriteFile(self, []byte("0::/\n"), 0o644)
	var m scheduler.LocalMem
	localMemContainer(&m, root, self)
	if m.ContainerLimitMiB != 8192 || m.ContainerUsedMiB != 2048 || m.ContainerUnlimited || m.ContainerErr != "" {
		t.Fatalf("limited: %+v", m)
	}
	os.WriteFile(filepath.Join(root, "memory.max"), []byte("max\n"), 0o644)
	m = scheduler.LocalMem{}
	localMemContainer(&m, root, self)
	if !m.ContainerUnlimited || m.ContainerLimitMiB != 0 {
		t.Fatalf("max: %+v", m)
	}
	m = scheduler.LocalMem{}
	localMemContainer(&m, t.TempDir(), self)
	if m.ContainerErr == "" {
		t.Fatalf("no cgroup: %+v", m)
	}
}

// A role is only ever held to a real limit (review S1, the release
// reviewer's decision): at start, a container without a memory limit
// ("max") or one whose limit cannot be read turns local launches off with
// the reason, said once; a real limit leaves them as the allowlist says.
func TestLocalMemOff_FailsClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroups are Linux only")
	}
	fake := func(max string) string {
		root := t.TempDir()
		for n, v := range map[string]string{"cgroup.controllers": "memory\n", "memory.max": max + "\n", "memory.current": "1048576\n"} {
			os.WriteFile(filepath.Join(root, n), []byte(v), 0o644)
		}
		return root
	}
	if why := localMemOff(fake("8589934592"), ""); why != "" {
		t.Fatalf("a real limit: %q", why)
	}
	maxWhy := localMemOff(fake("max"), "")
	if maxWhy != "the scheduler's container has no memory limit (memory.max is max), so a role could take all of the machine's memory; give the service a memory limit (mem_limit)" {
		t.Fatalf("max: %q", maxWhy)
	}
	if why := localMemOff(t.TempDir(), ""); !strings.HasPrefix(why, "the scheduler container's memory limit cannot be read (no cgroup memory controller under ") {
		t.Fatalf("unreadable: %q", why)
	}
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+strings.Repeat("ab", 32))
	var logs bytes.Buffer
	l := localLaunch(nil, enginestore.Open(t.TempDir()), t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(&logs, nil)), "", maxWhy)
	if s := l.Status(); s.On || !strings.HasSuffix(s.Off, maxWhy) {
		t.Fatalf("launches on %v off %q", s.On, s.Off)
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="local launches are off: the scheduler's container has no memory limit`) || strings.Contains(logs.String(), "may run") {
		t.Fatalf("start log:\n%s", logs.String())
	}
}

// At start, with an allowlist, a container without a memory limit runs no
// role: the start log says why, once, and never that roles may run.
func TestStartWithoutMemoryLimitTurnsLaunchesOff(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroups are Linux only")
	}
	root := t.TempDir()
	for n, v := range map[string]string{"cgroup.controllers": "memory\n", "memory.max": "max\n", "memory.current": "1048576\n"} {
		os.WriteFile(filepath.Join(root, n), []byte(v), 0o644)
	}
	self := filepath.Join(t.TempDir(), "cgroup")
	os.WriteFile(self, []byte("0::/\n"), 0o644)
	defer func(r, s string) { cgroupRoot, procSelfCgroup = r, s }(cgroupRoot, procSelfCgroup)
	cgroupRoot, procSelfCgroup = root, self
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+strings.Repeat("ab", 32))
	out := startLog(t, "listen: \"127.0.0.1:0\"\nlocal_node: host-1\ndefaults: {membership: agents}\nprofiles: {}\n", "")
	if strings.Count(out, `msg="local launches are off: the scheduler's container has no memory limit (memory.max is max)`) != 1 || strings.Contains(out, "may run") {
		t.Fatalf("start log:\n%s", out)
	}
}

// A build the allowlist pins stays protected from removal (main's
// local_allowlist use) also while local launches are off for one of the
// hardening's reasons: no memory limit, a data folder that could not be
// made private, no PID namespace of its own. The allowlist is the
// operator's pin, whatever stops launches now.
func TestAllowlistProtectsBuildsWhileLaunchesAreOff(t *testing.T) {
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b1", Platforms: map[string]map[string][]byte{envOr(scheduler.EnvLocalPlatform, scheduler.DefaultLocalPlatform()): {"server": []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(t.TempDir(), "engines"))
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	ref := enginestore.Ref{Engine: "toy", Build: "b1"}
	pkg, _ := st.Get(ref)
	t.Setenv(scheduler.EnvLocalEngines, "toy/b1@sha256:"+enginestore.BuildDigest(pkg))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, off := range map[string][]string{
		"no memory limit": {"", localMemOff(t.TempDir(), "")},
		"data folder":     {dataDirOffWords("/data/usage.db: read-only file system"), ""},
	} {
		l := localLaunch(nil, st, t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, log, off...)
		if l.Status().On {
			t.Fatalf("%s: launches on", name)
		}
		if e, ok := l.AllowlistEntry(ref); !ok || !strings.HasPrefix(e, "toy/b1@sha256:") {
			t.Fatalf("%s: the pinned build is not protected: %q %v", name, e, ok)
		}
	}
	// a Prepare that fails (here: no key folder; no PID namespace of its own
	// fails there too): launches off, the pin still protects
	defer func(f func() int) { geteuid = f }(geteuid)
	geteuid = func() int { return 0 }
	l := localLaunch(nil, st, t.TempDir(), "", 64999, 64999, log) // no key folder: Prepare fails, launches off
	if e, ok := l.AllowlistEntry(ref); l.Status().On || !ok || e == "" {
		t.Fatalf("Prepare failed: on %v, protected %v", l.Status().On, ok)
	} // no PID namespace of its own (prepareLocal: a test container always
	// has one): launches off with that reason, an ERROR, the pin protects
	defer func(f func(*scheduler.LocalLaunch) error) { prepareLocal = f }(prepareLocal)
	prepareLocal = func(*scheduler.LocalLaunch) error {
		return fmt.Errorf("%w (pid:[4026531836])", scheduler.ErrNoOwnPIDNamespace)
	}
	var logs bytes.Buffer
	l = localLaunch(nil, st, t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(&logs, nil)))
	off := l.Status().Off
	if l.Status().On || !strings.Contains(off, scheduler.ErrNoOwnPIDNamespace.Error()) || !strings.Contains(off, "pid:[4026531836]") {
		t.Fatalf("no own PID namespace: on %v, off %q", l.Status().On, off)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "local launches are off: "+scheduler.ErrNoOwnPIDNamespace.Error()) {
		t.Fatalf("no ERROR for the PID namespace:\n%s", logs.String())
	}
	if _, ok := l.AllowlistEntry(ref); !ok {
		t.Fatal("no own PID namespace: the pinned build is not protected")
	}
}

// A malformed allowlist still pins every entry that parses (release review
// S1): launches are off with the malformed reason, and the valid entry's
// build is protected from removal.
func TestMalformedAllowlistStillPinsItsValidEntries(t *testing.T) {
	src := filepath.Join(t.TempDir(), "pkg")
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "toy", Build: "b2", Platforms: map[string]map[string][]byte{envOr(scheduler.EnvLocalPlatform, scheduler.DefaultLocalPlatform()): {"server": []byte("x")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(filepath.Join(t.TempDir(), "engines"))
	if _, err := st.Import(src); err != nil {
		t.Fatal(err)
	}
	ref := enginestore.Ref{Engine: "toy", Build: "b2"}
	pkg, _ := st.Get(ref)
	t.Setenv(scheduler.EnvLocalEngines, "toy/b2@sha256:"+enginestore.BuildDigest(pkg)+",toy/b9@sha256:XYZ")
	l := localLaunch(nil, st, t.TempDir(), filepath.Join(t.TempDir(), "keys"), 64999, 64999, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if l.Status().On || !strings.Contains(l.Status().Off, "malformed") {
		t.Fatalf("launches: on %v, off %q", l.Status().On, l.Status().Off)
	}
	if _, ok := l.AllowlistEntry(ref); !ok {
		t.Fatal("the valid entry of a malformed allowlist does not protect its build")
	}
}
