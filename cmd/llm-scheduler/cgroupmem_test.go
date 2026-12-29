package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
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
