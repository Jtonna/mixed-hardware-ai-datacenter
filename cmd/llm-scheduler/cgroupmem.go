package main

import (
	"os"
	"runtime"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cgroupmem"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Where this process's cgroup is read (tests set others).
var (
	cgroupRoot     = "/sys/fs/cgroup"
	procSelfCgroup = "/proc/self/cgroup"
)

// localMemContainer adds the scheduler container's cgroup memory limit and
// use to m (Linux only; elsewhere, and when it cannot be read, m says why).
func localMemContainer(m *scheduler.LocalMem, root, self string) {
	if runtime.GOOS != "linux" {
		m.ContainerErr = "not Linux: no cgroup"
		return
	}
	b, err := os.ReadFile(self)
	if err != nil {
		m.ContainerErr = err.Error()
		return
	}
	r, err := cgroupmem.Read(root, string(b))
	if err != nil {
		m.ContainerErr = err.Error()
		return
	}
	m.ContainerUnlimited = r.Unlimited
	if !r.Unlimited {
		m.ContainerLimitMiB, m.ContainerUsedMiB = int(r.LimitMiB), int(r.UsedMiB)
	}
}
