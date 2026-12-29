//go:build !potluck_e2e

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The release build has no test cgroup switch (second look): the variable
// changes nothing, and the name is not in the binary at all.
func TestReleaseBuildIgnoresTestCgroup(t *testing.T) {
	t.Setenv("LLM_SCHEDULER_TEST_CGROUP", t.TempDir())
	if r, s := cgroupPaths(); r != cgroupRoot || s != procSelfCgroup {
		t.Fatalf("the release build followed the variable: %q %q", r, s)
	}
	// the image is the release build: its Dockerfile passes no tag
	if df, err := os.ReadFile("../../deploy/Dockerfile"); err != nil || strings.Contains(string(df), "potluck_e2e") || strings.Contains(string(df), "-tags") {
		t.Fatalf("deploy/Dockerfile must build without tags (err %v)", err)
	}
	if testing.Short() {
		return
	}
	bin := filepath.Join(t.TempDir(), "llm-scheduler")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "LLM_SCHEDULER_TEST_CGROUP") {
		t.Fatal("the release binary holds the test cgroup variable's name")
	}
}
