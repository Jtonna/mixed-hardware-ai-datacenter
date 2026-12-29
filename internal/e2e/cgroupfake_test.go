package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeCgroupMount is a cgroup v2 mount for LLM_SCHEDULER_TEST_CGROUP: the
// test containers have no memory limit, and a scheduler without one runs
// no local role (hardening review S1). 16 GiB, 1 GiB held.
func fakeCgroupMount(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for n, v := range map[string]string{"cgroup.controllers": "memory\n", "memory.max": "17179869184\n",
		"memory.current": "1073741824\n", "memory.stat": "inactive_file 0\n"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
