package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// A model test counts for the platform it ran on; another node of the same
// platform is a warning.
func TestModelTestPlatform(t *testing.T) {
	move := func(f *fakeAPI, name, node string) { // name's twin is planned on node
		for _, p := range []string{name, name + "--script"} {
			f.plans[p]["host_node"] = node
			obj(list(f.plans[p]["placement"])[0])["id"] = node
		}
		obj(list(obj(f.plans[name]["memory"])["nodes"])[0])["id"] = node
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
