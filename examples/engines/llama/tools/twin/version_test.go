package main

import (
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func init() { Commit = testCommit } // a test binary records no commit

// test and swap --model-test need the tool of the commit the scheduler
// runs; both commits are named, and one that is not known is refused.
func TestModelTestNeedsTheSchedulersCommit(t *testing.T) {
	const other = "fedcba9876543210fedcba9876543210fedcba98"
	for _, c := range []struct {
		name, about, commit string
		says                []string // nil: accepted
	}{
		{"the release build's version", "v1-0123456", testCommit, nil},
		{"a stamp of 12 digits", "v1-0123456", testCommit[:12], nil},
		{"the version is the commit", testCommit, testCommit[:12], nil},
		{"git describe", "v1.2-14-g0123456", testCommit, nil},
		{"another scheduler", "v2-" + other[:7], testCommit, []string{other[:7], testCommit}},
		{"another tool", "v1-0123456", other, []string{"0123456", other}},
		{"a version without a commit", "0.1.13", testCommit, []string{`"0.1.13" names no commit`, testCommit}},
		{"dev", "dev", testCommit, []string{"names no commit"}},
		{"a changed tree", "v1-0123456-dirty", testCommit, []string{"names no commit"}},
		{"no version", "", testCommit, []string{"names no commit"}},
		{"a tool stamped with no commit", "v1-0123456", "unknown", []string{`stamped with "unknown"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, url := family(t)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
				t.Fatal(errs)
			}
			loads := f.loads
			f.about, Commit = c.about, c.commit
			f.answers["beta--script"] = f.answers["alpha--script"]
			defer func() { Commit = testCommit }()
			for _, args := range [][]string{
				{"swap", "--api", url, "--profiles", "beta", "--model-test", file},
				{"test", "beta", "--api", url, "--file", file, "--apply"},
			} {
				code, _, errs := tool(t, args...)
				if (code == 0) != (c.says == nil) || slices.ContainsFunc(c.says, func(s string) bool { return !strings.Contains(errs, s) }) {
					t.Errorf("%s: exit %d: %s", args[0], code, errs)
				}
			}
			if c.says != nil && f.loads != loads {
				t.Error("it loaded")
			}
		})
	}
}

// Without a stamp the commit is the one go build recorded, never of a
// changed tree.
func TestToolCommitFromTheBuild(t *testing.T) {
	build := func(kv ...string) *debug.BuildInfo {
		bi := &debug.BuildInfo{}
		for i := 0; i < len(kv); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return bi
	}
	for _, c := range []struct {
		stamp string
		bi    *debug.BuildInfo
		want  string
		says  string
	}{
		{"", build("vcs.revision", testCommit, "vcs.modified", "false"), testCommit, ""},
		{"", build("vcs.revision", testCommit, "vcs.modified", "true"), "", "with changes"},
		{"", build(), "", "does not know the commit"},
		{"", nil, "", "does not know the commit"},
		{"abcdef0", build("vcs.revision", testCommit), "abcdef0", ""},
	} {
		got, err := commitOf(c.stamp, c.bi)
		if got != c.want || (err == nil) != (c.says == "") || (err != nil && !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%q %v: %q, %v", c.stamp, c.bi, got, err)
		}
	}
}

// The other commands do not ask for the scheduler's commit.
func TestOtherCommandsDoNotNeedTheCommit(t *testing.T) {
	f, url := family(t)
	f.about = "dev"
	if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha,beta"); code != 0 {
		t.Fatal(errs)
	}
}

// A model test counts for the platform it ran on; another node of the same
// platform is a warning.
func TestModelTestPlatform(t *testing.T) {
	move := func(f *fakeAPI, name, node string) { // name's twin is planned on node
		for _, p := range []string{name, name + "--script"} {
			f.plans[p]["host_node"] = node
			obj(list(f.plans[p]["placement"])[0])["id"] = node
			obj(list(obj(f.plans[p]["memory"])["nodes"])[0])["id"] = node
		}
		obj(list(obj(f.plans[name+"--script"]["script"])["roles"])[0])["node"] = node
	}
	fleetOn := func(t *testing.T, node string) (*fakeAPI, string, string) {
		f, url := family(t)
		file := filepath.Join(t.TempDir(), "tests.jsonl")
		if code, v, errs := runModelTest(t, url, file, "alpha"); code != 0 || v["platform"] != "linux-x86_64-cuda" || !strings.Contains(errs, "passed on [node-1] (platform linux-x86_64-cuda)") {
			t.Fatalf("%v %s", v["platform"], errs)
		}
		// beta's plan as its script gives it, then moved
		if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha,beta"); code != 0 {
			t.Fatal(errs)
		}
		f.render = false
		move(f, "beta", node)
		f.profiles["beta"]["force_nodes"] = []any{node}
		f.profiles["beta--script"]["options"].(map[string]any)["node"] = node
		return f, url, file
	}
	swap := func(t *testing.T, url, file string) (int, string) {
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha,beta", "--model-test", file)
		return code, errs
	}
	t.Run("the tested node", func(t *testing.T) {
		_, url, file := fleetOn(t, "node-1")
		code, errs := swap(t, url, file)
		if code != 0 || strings.Contains(errs, "WARNING") || strings.Count(errs, "node node-1, platform linux-x86_64-cuda") != 2 {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("another node", func(t *testing.T) {
		_, url, file := fleetOn(t, "node-2")
		code, errs := swap(t, url, file)
		if code != 0 || strings.Count(errs, "WARNING") != 1 || !strings.Contains(errs, "WARNING: beta runs on node node-2, but its model was tested on node node-1") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("another platform", func(t *testing.T) {
		f, url, file := fleetOn(t, "node-3")
		code, errs := swap(t, url, file)
		if code != 1 || !strings.Contains(errs, "beta is planned on node-3, platform linux-x86_64-vulkan") || !strings.Contains(errs, "alpha--script on [node-1] (linux-x86_64-cuda)") {
			t.Fatalf("exit %d: %s", code, errs)
		}
		// tested on that platform too: both swap, whichever line is newer,
		// and a failed test there counts for that platform only
		tests, err := readModelTests(file)
		if err != nil {
			t.Fatal(err)
		}
		x := tests[0]
		x.Twin, x.Platform, x.Nodes = "beta--script", "linux-x86_64-vulkan", []string{"node-3"}
		if err := appendRecord(file, &x); err != nil {
			t.Fatal(err)
		}
		if code, errs := swap(t, url, file); code != 0 || strings.Contains(errs, "WARNING") {
			t.Fatalf("exit %d: %s", code, errs)
		}
		x.Pass = false
		if err := appendRecord(file, &x); err != nil {
			t.Fatal(err)
		}
		code, errs = swap(t, url, file)
		if code != 1 || !strings.Contains(errs, "beta refused") || !strings.Contains(errs, "did not pass") || strings.Contains(errs, "alpha refused") {
			t.Fatalf("exit %d: %s", code, errs)
		}
		// a node of no known platform
		delete(f.platforms, "node-3")
		if code, errs := swap(t, url, file); code != 1 || !strings.Contains(errs, "platform of node node-3") {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
	t.Run("the test needs the platform", func(t *testing.T) {
		f, url := family(t)
		delete(f.platforms, "node-1")
		file := filepath.Join(t.TempDir(), "tests.jsonl")
		if code, _, errs := runModelTest(t, url, file, "alpha"); code != 1 || !strings.Contains(errs, "platform of node node-1") || f.loads != 0 {
			t.Fatalf("exit %d: %s", code, errs)
		}
	})
}
