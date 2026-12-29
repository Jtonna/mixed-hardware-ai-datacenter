package scheduler

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeProc is a procfs tree for pidNamespaceOwn: self's PID namespace
// link, and for each process its stat (pid, ppid) and cgroup. self is the
// pid self stands for.
type fakeProc struct {
	ns    string
	self  int
	procs map[int]fakeProcess
}

type fakeProcess struct {
	ppid   int
	cgroup string // "" leaves the file out (unreadable)
}

func (f fakeProc) write(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for pid, p := range f.procs {
		dir := filepath.Join(root, strconv.Itoa(pid))
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "stat"), []byte(strconv.Itoa(pid)+" (a) b) S "+strconv.Itoa(p.ppid)+" 1 1 0\n"), 0o644)
		if p.cgroup != "" {
			os.WriteFile(filepath.Join(dir, "cgroup"), []byte(p.cgroup), 0o644)
		}
	}
	if f.self != 0 {
		os.Symlink(strconv.Itoa(f.self), filepath.Join(root, "self"))
	}
	if f.ns != "" {
		os.MkdirAll(filepath.Join(root, strconv.Itoa(f.self), "ns"), 0o755)
		os.Symlink(f.ns, filepath.Join(root, strconv.Itoa(f.self), "ns", "pid"))
	}
	return root
}

const ctrCgroup = "0::/\n"

// A PID namespace counts as the scheduler's own only when it is not the
// kernel's initial one, PID 1 of it is in the scheduler's cgroup, and the
// scheduler descends from that PID 1. Otherwise (a namespace shared with
// the host on a nested host, another container's namespace, a process
// entered from outside, a file that cannot be read) local launches are
// off and nothing is killed by uid.
func TestPIDNamespaceOwn_Cases(t *testing.T) {
	v1 := "12:pids:/docker/abc\n11:memory:/docker/abc\n0::/docker/abc\n"
	v1host := "12:pids:/init.scope\n11:memory:/docker/abc\n0::/docker/abc\n" // one controller differs
	for name, c := range map[string]struct {
		f    fakeProc
		own  bool
		word string
	}{
		"own, under an init":             {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {1, ctrCgroup}}}, true, ""},
		"own, deeper":                    {fakeProc{"pid:[4026532300]", 30, map[int]fakeProcess{1: {0, ctrCgroup}, 20: {1, ctrCgroup}, 30: {20, ctrCgroup}}}, true, ""},
		"own, is PID 1":                  {fakeProc{"pid:[4026532300]", 1, map[int]fakeProcess{1: {0, ctrCgroup}}}, true, ""},
		"own, cgroup v1":                 {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, v1}, 9: {1, v1}}}, true, ""},
		"the kernel's initial namespace": {fakeProc{hostPIDNamespace, 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {1, ctrCgroup}}}, false, "host's"},
		// --pid=host on a nested host (a VM's or an outer container's namespace):
		// PID 1 is that host's init, in its own cgroup
		"nested host, private cgroup namespace": {fakeProc{"pid:[4026532293]", 900, map[int]fakeProcess{1: {0, "0::/../../..\n"}, 800: {1, "0::/../..\n"}, 900: {800, ctrCgroup}}}, false, "cgroup"},
		"nested host, host cgroup namespace":    {fakeProc{"pid:[4026532293]", 900, map[int]fakeProcess{1: {0, "0::/init.scope\n"}, 800: {1, "0::/system.slice/containerd.service\n"}, 900: {800, "0::/docker/abc\n"}}}, false, "cgroup"},
		"cgroup v1, one controller differs":     {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, v1host}, 9: {1, v1}}}, false, "cgroup"},
		// pid: service:<other>: PID 1 is the other container's init
		"another container's namespace": {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, "0::/docker/other\n"}, 9: {0, "0::/docker/abc\n"}}}, false, "cgroup"},
		// entered from outside (setns, nsenter, an exec into a container)
		"not under PID 1":            {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {0, ctrCgroup}}}, false, "PID 1"},
		"unreadable cgroup of PID 1": {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, ""}, 9: {1, ctrCgroup}}}, false, "cgroup"},
		"unreadable own cgroup":      {fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {1, ""}}}, false, "cgroup"},
		"unreadable namespace":       {fakeProc{"", 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {1, ctrCgroup}}}, false, ""},
		"a broken parent chain":      {fakeProc{"pid:[4026532300]", 30, map[int]fakeProcess{1: {0, ctrCgroup}, 30: {20, ctrCgroup}}}, false, ""},
	} {
		own, err := pidNamespaceOwn(c.f.write(t))
		if own != c.own || (!own && err == nil) || (c.word != "" && (err == nil || !strings.Contains(err.Error(), c.word))) {
			t.Errorf("%s: own %v, err %v", name, own, err)
		}
	}
}

// A parent loop ends.
func TestPIDNamespaceOwn_ParentLoopEnds(t *testing.T) {
	f := fakeProc{"pid:[4026532300]", 9, map[int]fakeProcess{1: {0, ctrCgroup}, 9: {10, ctrCgroup}, 10: {9, ctrCgroup}}}
	if own, err := pidNamespaceOwn(f.write(t)); own || err == nil {
		t.Fatalf("loop: own %v err %v", own, err)
	}
}

// ownPIDNamespace reads the namespace through pidNamespaceOwn: a fake tree
// of a nested host is not the scheduler's own.
func TestOwnPIDNamespace_ReadsTheProcessTree(t *testing.T) {
	defer func(r string) { procRoot = r }(procRoot)
	procRoot = fakeProc{"pid:[4026532293]", 900, map[int]fakeProcess{1: {0, "0::/init.scope\n"}, 900: {1, "0::/docker/abc\n"}}}.write(t)
	if own, err := ownPIDNamespace(); own || err == nil || !strings.Contains(err.Error(), "cgroup") {
		t.Fatalf("own %v, err %v", own, err)
	}
}
