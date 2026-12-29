//go:build potluck_e2e

package main

import "os"

// testCgroup: in a binary built with the potluck_e2e tag only (the
// end-to-end tests build the scheduler so, internal/e2e/cluster_test.go),
// LLM_SCHEDULER_TEST_CGROUP names a fake cgroup v2 mount whose root is
// this process's cgroup. The release build and the image have no such
// switch (testcgroup_release.go).
func testCgroup() (string, bool) {
	v := os.Getenv("LLM_SCHEDULER_TEST_CGROUP")
	return v, v != ""
}
