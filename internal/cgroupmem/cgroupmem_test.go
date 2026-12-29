package cgroupmem

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for n, v := range files {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const mib = 1 << 20

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// cgroup v2 in a container with its own namespace (0::/): the limit, the
// use less the inactive file cache, and "max" as unlimited.
func TestRead_V2(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "cpu memory pids\n", "memory.max": itoa(8192*mib) + "\n",
		"memory.current": itoa(3000*mib) + "\n", "memory.stat": "anon 100\nfile 200\ninactive_file " + itoa(1000*mib) + "\nactive_file 5\n"})
	r, err := Read(root, "0::/\n")
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != 2 || r.Unlimited || r.LimitMiB != 8192 || r.UsedMiB != 2000 || r.AvailableMiB() != 6192 {
		t.Fatalf("v2 reading %+v avail %d", r, r.AvailableMiB())
	}
	write(t, root, map[string]string{"memory.max": "max\n"})
	if r, err = Read(root, "0::/\n"); err != nil || !r.Unlimited || r.LimitMiB != 0 || r.AvailableMiB() != 0 {
		t.Fatalf("v2 max: %+v %v", r, err)
	}
}

// v2 without a cgroup namespace: the process's own path under the root is
// read when it is there, the root itself when not.
func TestRead_V2NestedPath(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "memory\n", "memory.max": "max\n", "memory.current": "0\n",
		"system.slice/docker-abc.scope/memory.max": itoa(512*mib) + "\n", "system.slice/docker-abc.scope/memory.current": itoa(100*mib) + "\n"})
	r, err := Read(root, "0::/system.slice/docker-abc.scope\n")
	if err != nil || r.LimitMiB != 512 || r.UsedMiB != 100 || r.Dir != filepath.Join(root, "system.slice", "docker-abc.scope") {
		t.Fatalf("nested: %+v %v", r, err)
	}
	if r, err = Read(root, "0::/not/here\n"); err != nil || !r.Unlimited || r.Dir != root {
		t.Fatalf("missing path falls back to the root: %+v %v", r, err)
	}
}

// cgroup v1: memory.limit_in_bytes, usage less total_inactive_file, and
// the kernel's no-limit value as unlimited.
func TestRead_V1(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"memory/memory.limit_in_bytes": itoa(4096*mib) + "\n", "memory/memory.usage_in_bytes": itoa(1500*mib) + "\n",
		"memory/memory.stat": "cache 1\ntotal_inactive_file " + itoa(500*mib) + "\n"})
	r, err := Read(root, "12:memory:/docker/abc\n11:cpu,cpuacct:/docker/abc\n")
	if err != nil || r.Version != 1 || r.LimitMiB != 4096 || r.UsedMiB != 1000 || r.Unlimited {
		t.Fatalf("v1: %+v %v", r, err)
	}
	write(t, root, map[string]string{"memory/memory.limit_in_bytes": "9223372036854771712\n"})
	if r, err = Read(root, "12:memory:/\n"); err != nil || !r.Unlimited {
		t.Fatalf("v1 no limit: %+v %v", r, err)
	}
}

// Nothing to read, and a malformed limit: errors, never a made-up figure.
func TestRead_Errors(t *testing.T) {
	if _, err := Read(t.TempDir(), ""); err == nil {
		t.Fatal("no controller: no error")
	}
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "memory\n", "memory.max": "lots\n", "memory.current": "1\n"})
	if _, err := Read(root, "0::/\n"); err == nil {
		t.Fatal("malformed memory.max: no error")
	}
}

// The smallest bound of the own cgroup and its ancestors counts (review
// S1): a bare install whose limit sits on a parent slice, not on the
// process's own cgroup. Each level's room is its limit less its own use;
// a level without a memory file (the root cgroup) or with "max" bounds
// nothing.
func TestRead_V2Ancestors(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "memory\n", "memory.current": itoa(50000*mib) + "\n",
		"a/memory.max": itoa(4096*mib) + "\n", "a/memory.current": itoa(3000*mib) + "\n",
		"a/b/memory.max": "max\n", "a/b/memory.current": itoa(1000*mib) + "\n",
		"a/b/c/memory.max": itoa(8192*mib) + "\n", "a/b/c/memory.current": itoa(500*mib) + "\n"})
	r, err := Read(root, "0::/a/b/c\n")
	if err != nil || r.Unlimited || r.LimitMiB != 4096 || r.UsedMiB != 3000 || r.Dir != filepath.Join(root, "a") {
		t.Fatalf("ancestor bound: %+v %v", r, err)
	}
	write(t, root, map[string]string{"a/memory.max": "max\n", "a/b/c/memory.max": "max\n"})
	if r, err = Read(root, "0::/a/b/c\n"); err != nil || !r.Unlimited {
		t.Fatalf("no level has a limit: %+v %v", r, err)
	}
	write(t, root, map[string]string{"a/memory.max": "lots\n"})
	if _, err = Read(root, "0::/a/b/c\n"); err == nil {
		t.Fatal("a malformed ancestor limit: no error")
	}
}

// v1: the same walk under the memory hierarchy.
func TestRead_V1Ancestors(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"memory/memory.limit_in_bytes": "9223372036854771712\n", "memory/memory.usage_in_bytes": "1\n",
		"memory/p/memory.limit_in_bytes": itoa(2048*mib) + "\n", "memory/p/memory.usage_in_bytes": itoa(1024*mib) + "\n",
		"memory/p/q/memory.limit_in_bytes": "9223372036854771712\n", "memory/p/q/memory.usage_in_bytes": itoa(10*mib) + "\n"})
	r, err := Read(root, "12:memory:/p/q\n")
	if err != nil || r.Unlimited || r.LimitMiB != 2048 || r.UsedMiB != 1024 {
		t.Fatalf("v1 ancestor bound: %+v %v", r, err)
	}
}

// The own cgroup folder without the limit file (the memory controller not
// enabled down to it): the nearest folder above it that has one is read,
// not the mount's root (release review N2).
func TestRead_OwnFolderWithoutLimitFile(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "memory\n", "memory.max": "max\n", "memory.current": "0\n",
		"a/memory.max": itoa(1024*mib) + "\n", "a/memory.current": itoa(24*mib) + "\n", "a/b/cgroup.procs": "1\n"})
	if r, err := Read(root, "0::/a/b\n"); err != nil || r.Unlimited || r.LimitMiB != 1024 || r.Dir != filepath.Join(root, "a") {
		t.Fatalf("own folder without memory.max: %+v %v", r, err)
	}
	v1 := t.TempDir()
	write(t, v1, map[string]string{"memory/memory.limit_in_bytes": "9223372036854771712\n", "memory/memory.usage_in_bytes": "0\n",
		"memory/a/memory.limit_in_bytes": itoa(2048*mib) + "\n", "memory/a/memory.usage_in_bytes": itoa(48*mib) + "\n", "memory/a/b/cgroup.procs": "1\n"})
	if r, err := Read(v1, "4:memory:/a/b\n"); err != nil || r.Unlimited || r.LimitMiB != 2048 {
		t.Fatalf("v1 own folder without the limit file: %+v %v", r, err)
	}
}

// A limit under 1 MiB is not read as 0 (no figure): it is an error, so a
// role waits and local launches are off (release review N3).
func TestRead_LimitUnderOneMiBFailsClosed(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"cgroup.controllers": "memory\n", "memory.max": "524288\n", "memory.current": "0\n"})
	if r, err := Read(root, "0::/\n"); err == nil {
		t.Fatalf("v2 512 KiB: %+v", r)
	}
	v1 := t.TempDir()
	write(t, v1, map[string]string{"memory/memory.limit_in_bytes": "4096\n", "memory/memory.usage_in_bytes": "0\n"})
	if r, err := Read(v1, "4:memory:/\n"); err == nil {
		t.Fatalf("v1 4 KiB: %+v", r)
	}
}
