package main

import (
	"os"
	"runtime"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cgroupmem"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Where this process's cgroup is read (tests set others). envTestCgroup
// names a fake cgroup mount instead (the end-to-end tests, whose
// containers have no memory limit); its own cgroup is then the mount's
// root.
var (
	cgroupRoot     = "/sys/fs/cgroup"
	procSelfCgroup = "/proc/self/cgroup"
)

const envTestCgroup = "LLM_SCHEDULER_TEST_CGROUP"

// cgroupPaths is cgroupRoot and procSelfCgroup, or envTestCgroup's folder
// and "" (the root's own cgroup).
func cgroupPaths() (root, self string) {
	if v := os.Getenv(envTestCgroup); v != "" {
		return v, ""
	}
	return cgroupRoot, procSelfCgroup
}

// localMemOff is why local launches are off for memory at start ("" when a
// real limit can be read): a role is only ever held to a real limit, so a
// container without one, or one whose limit cannot be read, runs none
// (review S1; the release reviewer's decision for "max").
func localMemOff(root, self string) string {
	var m scheduler.LocalMem
	localMemContainer(&m, root, self)
	switch {
	case m.ContainerErr != "":
		return "the scheduler container's memory limit cannot be read (" + m.ContainerErr + "), so a role could not be held to it"
	case m.ContainerUnlimited:
		return "the scheduler's container has no memory limit (memory.max is max), so a role could take all of the machine's memory; give the service a memory limit (mem_limit)"
	}
	return ""
}

// localMemContainer adds the scheduler container's cgroup memory limit and
// use to m (Linux only; elsewhere, and when it cannot be read, m says why).
func localMemContainer(m *scheduler.LocalMem, root, self string) {
	if runtime.GOOS != "linux" {
		m.ContainerErr = "not Linux: no cgroup"
		return
	}
	b := []byte("0::/\n")
	if self != "" {
		var err error
		if b, err = os.ReadFile(self); err != nil {
			m.ContainerErr = err.Error()
			return
		}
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
