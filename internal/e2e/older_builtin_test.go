package e2e

import (
	"encoding/json"
	"fmt"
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
//  1. The older scheduler (POTLUCK_OLDER_SCHEDULER, as above) imports built-in
//     profiles: one with many fields, one with its kind written, and two with
//     placement fields.
//  2. This build, as it ships (no test tags), starts on that database, does
//     not run them, and writes revisions of its own, one of them a restore
//     from the trash that finds the alias of a stored profile taken.
//  3. The older scheduler starts again: each profile has every field it had.
//     A setting this build no longer has went with the first revision it
//     wrote, so the older scheduler runs on its default for it: here the paths
//     of its engine's program and sizing tool. A configuration rollback on the
//     older scheduler, to its own last revision, brings them back
//     (docs/runbook.md, section F), and after a restart every profile loads.
//
// An older scheduler that no longer runs such profiles itself proves nothing:
// the test fails and says which one to give.
func TestOlderSchedulerLoadsTheBuiltinProfilesThisBuildKept(t *testing.T) {
	older := os.Getenv("POTLUCK_OLDER_SCHEDULER")
	if older == "" {
		t.Skip("POTLUCK_OLDER_SCHEDULER is not set: run scripts/scheduler-db-older-check.sh")
	}
	probe := filepath.Join(t.TempDir(), "probe.yaml")
	if err := os.WriteFile(probe, []byte("profiles:\n  kept: {model: kept.gguf, ctx: 2048}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command(older, "import-config", "--check", "--no-model-check", "--data-dir", t.TempDir(), probe).CombinedOutput(); strings.Contains(string(out), "were removed") {
		t.Fatalf("the older scheduler does not run built-in profiles either, so this proves nothing: give a commit from before they were removed (scripts/scheduler-db-older-check.sh has one by default)\n%s", out)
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
	// the older scheduler runs these profiles with its engine's program, and sizes them with a tool of it
	o := options{defaults: "  server_bin: \"${FAKELLAMA}\"\n  fit_params_bin: \"${FAKELLAMA}\"\n", topLevel: "data_dir: \"" + filepath.ToSlash(dataDir) + "\"\n", profiles: `  kept:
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
  written:
    kind: llama
    engine: llama
    model: written.gguf
    ctx: 2048
    needs_mib: 500
  placed:
    model: placed.gguf
    ctx: 2048
    needs_mib: 500
    force_nodes: [pod-a]
    tensor_split: [1]
  hosted:
    kind: llama
    model: hosted.gguf
    ctx: 2048
    needs_mib: 500
    allow_tiers: [1]
    max_nodes: 2
    host: server
    host_device_first: true
  trashed:
    model: trashed.gguf
    ctx: 2048
    needs_mib: 500
    aliases: [trashed-too]
`}
	ids := []string{"kept", "written", "placed", "hosted"}
	o.members = append(o.members, smallNode(psA, "pod-a", "192.0.2.2"))
	start := func(bin string, keep bool) *cluster {
		saved := schedBin
		defer func() { schedBin = saved }()
		schedBin, o.keepConfig = bin, keep
		return startCluster(t, o)
	}

	c := start(older, false)
	if status, body := c.chat("kept", false); status != 200 {
		t.Fatalf("the older scheduler did not serve kept: %d %s", status, body)
	}
	tool := c.jsonGet("/api/config/settings")["settings"].(map[string]any)["fit_params_bin"]
	was := c.jsonGet("/api/config/export")
	before := was["profiles"].(map[string]any)
	stopCluster(t, c)

	c = start(shipped, true)
	for _, name := range append([]string{"kept-too"}, ids...) {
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
	// a restore from the trash while a script has the alias of the file's
	// profile: the row it leaves must be one the older scheduler starts on too
	status, body := c.post("/api/models/delete/trashed.gguf", `{"comment":"x"}`)
	var item struct {
		TrashID string `json:"trash_id"`
	}
	if err := json.Unmarshal([]byte(body), &item); status != 200 || err != nil {
		t.Fatalf("delete trashed.gguf: %d %s", status, body)
	}
	if status, body := c.post("/api/config/profiles", scriptProfile("taker", "trashed-too")); status != 201 {
		t.Fatalf("a script with the alias: %d %s", status, body)
	}
	if status, body := c.post("/api/models/trash/"+item.TrashID+"/restore", `{"comment":"x","rename_taken":true}`); status != 200 || !strings.Contains(body, `"id":"trashed"`) {
		t.Fatalf("restore: %d %s", status, body)
	}
	revision := c.jsonGet("/api/config/export")["revision"]
	stopCluster(t, c)

	c = start(older, true)
	now := c.jsonGet("/api/config/export")
	profiles := now["profiles"].(map[string]any)
	if now["revision"] != revision || profiles["added"] == nil || profiles["taker"] == nil || profiles["trashed"] != nil {
		t.Fatalf("the older scheduler runs revision %v, this build wrote %v", now["revision"], revision)
	}
	for _, id := range ids {
		if before[id] == nil || !reflect.DeepEqual(profiles[id], before[id]) {
			t.Fatalf("%s after this build: %v\nbefore: %v", id, profiles[id], before[id])
		}
	}
	if v := c.jsonGet("/api/config/settings")["settings"].(map[string]any)["fit_params_bin"]; tool == nil || v == tool {
		t.Fatalf("fit_params_bin was %v and is %v after this build's revision: this build should have dropped it", tool, v)
	}
	// this build's own revision loads there once the settings are back
	if status, body, _ := c.do("PATCH", "/api/config/settings", fmt.Sprintf(`{"server_bin":%q,"fit_params_bin":%q}`, tool, tool)); status != 200 {
		t.Fatalf("the older scheduler does not take its two settings: %d %s", status, body)
	}
	stopCluster(t, c)
	c = start(older, true)
	if status, body := c.chat("written", false); status != 200 {
		t.Fatalf("the older scheduler does not load a profile of this build's revision: %d %s", status, body)
	}
	if status, body := c.post(fmt.Sprintf("/api/config/revisions/%v/rollback", was["revision"]), `{}`); status != 200 {
		t.Fatalf("the older scheduler does not go back to its own revision %v: %d %s", was["revision"], status, body)
	}
	if v := c.jsonGet("/api/config/settings")["settings"].(map[string]any)["fit_params_bin"]; v != tool {
		t.Fatalf("fit_params_bin was %v and is %v after the rollback", tool, v)
	}
	stopCluster(t, c)
	c = start(older, true)
	for name, id := range map[string]string{"kept-too": "kept", "written": "written", "placed": "placed", "hosted": "hosted", "trashed-too": "trashed"} {
		if status, body := c.chat(name, false); status != 200 {
			t.Fatalf("the older scheduler does not load %s again: %d %s", id, status, body)
		}
		c.waitFor(id+" loaded", 15*time.Second, func() bool {
			for _, r := range c.running() {
				if r.Model == id {
					return true
				}
			}
			return false
		})
	}
}
