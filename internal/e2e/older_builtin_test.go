package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestOlderSchedulerLoadsTheBuiltinProfilesThisBuildKept: the way back for
// built-in profiles, which this version stores and does not run.
//
//  1. The older scheduler (POTLUCK_OLDER_SCHEDULER, as above) imports a
//     built-in profile with many fields.
//  2. This build, as it ships (no test tags), starts on that database, does
//     not run the profile, and writes two revisions of its own.
//  3. The older scheduler starts again: the profile has every field it had,
//     and loads.
//
// An older scheduler that no longer runs such profiles itself has nothing
// to go back to: the test is skipped.
func TestOlderSchedulerLoadsTheBuiltinProfilesThisBuildKept(t *testing.T) {
	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		t.Skip("POTLUCK_OLDER_SCHEDULER is not set: run scripts/scheduler-db-older-check.sh")
	}
	shipped := filepath.Join(t.TempDir(), exe("llm-scheduler"))
	build := exec.Command("go", "build", "-o", shipped, "./cmd/llm-scheduler")
	build.Dir = moduleRoot()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the scheduler as it ships: %v\n%s", err, out)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	o := options{topLevel: "data_dir: \"" + filepath.ToSlash(dataDir) + "\"\n", profiles: `  kept:
    model: kept.gguf
    ctx: 2048
    parallel: 2
    kv_quant: q8_0
    flash_attn: true
    extra_args: ["--jinja"]
    needs_mib: 500
    ttl: 10m
    aliases: [kept-too]
    display_name: Kept
    description: a built-in profile
    stage: production
`}
	o.members = append(o.members, ps5(psA, "ps5-a", "192.0.2.2"))
	start := func(bin string, keep bool) *cluster {
		saved := schedBin
		defer func() { schedBin = saved }()
		schedBin, o.keepConfig = bin, keep
		return startCluster(t, o)
	}

	c := start(older, false)
	if status, body := c.chat("kept", false); status == 404 && strings.Contains(body, "were removed") {
		t.Skipf("the older scheduler does not run built-in profiles either: %s", body)
	} else if status != 200 {
		t.Fatalf("the older scheduler did not serve kept: %d %s", status, body)
	}
	before := c.jsonGet("/api/config/export")["profiles"].(map[string]any)["kept"]
	stopCluster(t, c)

	c = start(shipped, true)
	for _, name := range []string{"kept", "kept-too"} {
		if status, body := c.chat(name, false); status != 404 {
			t.Fatalf("this build's answer for %s: %d %s", name, status, body)
		}
	}
	if status, body, _ := c.do("PATCH", "/api/config/settings", `{"queue_timeout":"70s"}`); status != 200 {
		t.Fatalf("a setting: %d %s", status, body)
	}
	if status, body := c.post("/api/config/profiles", `{"id":"added","kind":"command","cmd":"/bin/true --port ${PORT}","needs_mib":100}`); status != 201 {
		t.Fatalf("a new profile: %d %s", status, body)
	}
	revision := c.jsonGet("/api/config/export")["revision"]
	stopCluster(t, c)

	c = start(older, true)
	now := c.jsonGet("/api/config/export")
	profiles := now["profiles"].(map[string]any)
	if now["revision"] != revision || profiles["added"] == nil {
		t.Fatalf("the older scheduler runs revision %v, this build wrote %v", now["revision"], revision)
	}
	if !reflect.DeepEqual(profiles["kept"], before) {
		t.Fatalf("kept after this build: %v\nbefore: %v", profiles["kept"], before)
	}
	if status, body := c.chat("kept-too", false); status != 200 {
		t.Fatalf("the older scheduler does not load kept again: %d %s", status, body)
	}
	c.waitFor("kept loaded", 15*time.Second, func() bool { return len(c.running()) == 1 && c.running()[0].Model == "kept" })
}
