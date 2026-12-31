package api

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// catalogOf is GET /api/models as key -> profile ids, sorted, and the
// entries by key.
func (se *scriptDelEnv) catalogOf() (map[string][]string, map[string]map[string]any) {
	se.t.Helper()
	st, m := se.cdo("GET", "/api/models", "", nil)
	if st != 200 {
		se.t.Fatalf("GET /api/models: %d %v", st, m)
	}
	ids, by := map[string][]string{}, map[string]map[string]any{}
	for _, x := range jlist(m["models"]) {
		e := jmap(x)
		key := jstr(e["key"])
		by[key], ids[key] = e, []string{}
		for _, p := range jlist(e["profiles"]) {
			ids[key] = append(ids[key], jstr(jmap(p)["id"]))
		}
		sort.Strings(ids[key])
	}
	return ids, by
}

// agree: the page and the delete check name the same script profiles, file by
// file.
func (se *scriptDelEnv) agree(when string) {
	se.t.Helper()
	ids, _ := se.catalogOf()
	for file, listed := range ids {
		if strings.HasPrefix(file, commandKey) {
			continue
		}
		lines := strings.Join(se.api.scriptsNamingFile(file), "\n")
		for _, p := range se.api.scriptProfiles() {
			if on, named := slices.Contains(listed, p.Name), strings.Contains(lines, "script profile "+p.Name+" names it"); on != named {
				se.t.Errorf("%s: %s: %s listed %v, the delete check names it %v", when, file, p.Name, on, named)
			}
		}
	}
}

// folderFile writes a file in a folder of the models folder.
func (se *scriptDelEnv) folderFile(name, body string) {
	se.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(se.dir, name)), 0o755); err != nil {
		se.t.Fatal(err)
	}
	se.file(name, body)
}

// A model file's entry lists the script profiles a delete of the file is
// refused for, and no other: both read one rule. A script profile that names
// no file keeps an entry of its own.
func TestCatalog_ScriptProfilesUnderTheFilesTheyName(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.file("v.gguf", "GGUF-longer-weights")
	se.file("old-w.gguf", "GGUF-old")
	if err := os.Link(filepath.Join(se.dir, "w.gguf"), filepath.Join(se.dir, "alias.gguf")); err != nil {
		t.Fatal(err)
	}
	se.profile("m--copy", map[string]any{"model": "w.gguf", "ctx": 2048, "needs_mib": 100})
	se.profile("tool", map[string]any{"kind": "command", "cmd": "serve ${PORT} w.gguf", "needs_mib": 10})
	script := func(id, src string, opts map[string]any) {
		se.profile(id, map[string]any{"kind": "script", "script": src, "options": opts})
	}
	toy := toyScriptFor(`engine("toy")`)
	script("m", toy, map[string]any{"weights": "w.gguf"})
	script("folder", toy, map[string]any{"weights": "w.gguf", "mirror": "/elsewhere/v.gguf"})
	script("both", toy, map[string]any{"weights": "w.gguf", "aux": "v.gguf"})
	script("longer", toy, map[string]any{"weights": "old-w.gguf"})
	script("intext", strings.Replace(toy, `req.options["weights"]`, `"v.gguf"`, 1), nil)
	script("comment", "# w.gguf\n"+computedName, map[string]any{"base": "w"})
	script("computed", computedName, map[string]any{"base": "w"})

	ids, by := se.catalogOf()
	for key, want := range map[string]string{
		"w.gguf":           `["both","folder","m","m--copy"]`,
		"alias.gguf":       `["both","folder","m"]`,
		"v.gguf":           `["both","folder","intext"]`,
		"old-w.gguf":       `["longer"]`,
		"command:computed": `["computed"]`,
		"command:comment":  `["comment"]`,
		"command:tool":     `["tool"]`,
	} {
		if got := engToJSON(ids[key]); got != want {
			t.Errorf("%s lists %s, want %s", key, got, want)
		}
	}
	if len(ids) != 7 {
		t.Errorf("entries: %v", ids)
	}
	se.agree("not loaded")
	if e := by["w.gguf"]; e["kind"] != "llama" || e["exists"] != true || e["profile_count"] != 4.0 || e["state"] != "not_loaded" {
		t.Errorf("w.gguf: %v", e)
	}

	// loaded: both its files say so, the loads count for the first (larger) one
	se.load("both")
	eventually(t, "both is ready under its files", func() bool {
		_, by = se.catalogOf()
		return by["w.gguf"]["state"] == "ready" && by["v.gguf"]["state"] == "ready"
	})
	if w, v := jnum(jmap(by["w.gguf"]["loads"])["count"]), jnum(jmap(by["v.gguf"]["loads"])["count"]); w != 0 {
		t.Errorf("loads: w.gguf %v, v.gguf %v: the smaller file counts none", w, v)
	}

	// the live channel's build reuses what it read, but not over a write
	if st, m := se.cdo("PUT", "/api/config/profiles/longer", engToJSON(map[string]any{"profile": map[string]any{"kind": "script", "script": toy,
		"options": map[string]any{"weights": "v.gguf"}}}), nil); st != 200 {
		t.Fatalf("change: %d %v", st, m)
	}
	snap, err := se.api.catalogBuild(context.Background(), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if v := string(snap.raw["v.gguf"]); !strings.Contains(v, `"id":"longer"`) || strings.Contains(string(snap.raw["old-w.gguf"]), `"id":"longer"`) {
		t.Errorf("after the change, v.gguf: %s", v)
	}
	se.agree("after a change")

	// nor over a file that arrives after the profile that names it
	script("early", toy, map[string]any{"weights": "late.gguf"})
	if ids, _ := se.catalogOf(); engToJSON(ids["command:early"]) != `["early"]` {
		t.Errorf("before its file is there: %v", ids)
	}
	se.file("late.gguf", "GGUF-late")
	se.api.catalogDirty(false) // the folder is read again at the next build, whatever asks for one
	if ids, _ := se.catalogOf(); engToJSON(ids["late.gguf"]) != `["early"]` {
		t.Errorf("once its file is there: %v", ids)
	}
	se.agree("a new file")
}

// A file in a folder of the models folder that only a script names has an
// entry with that profile, whatever its extension; so has one a plan names. A
// path that is not one of the models folder, or where nothing is, brings no
// entry.
func TestCatalog_ScriptFilesInFolders(t *testing.T) {
	se := newScriptDelEnv(t)
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "file-o"), []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	up, err := filepath.Rel(se.dir, filepath.Join(out, "file-o"))
	if err != nil {
		t.Fatal(err)
	}
	se.folderFile("folder-a/file-a", "weights")
	se.folderFile("folder-a/deep/file-b.gguf", "GGUF-weights")
	se.folderFile("folder-b/file-a", "others")
	se.folderFile("folder-b/file-c.gguf", "GGUF-planned")
	se.folderFile("folder-b/unnamed.gguf", "GGUF-unnamed")
	se.folderFile(".folder-h/file-h", "hidden")
	toy := toyScriptFor(`engine("toy")`)
	script := func(id, src string, opts map[string]any) {
		se.profile(id, map[string]any{"kind": "script", "script": src, "options": opts})
	}
	script("opt", toy, map[string]any{"weights": "folder-a/file-a"})
	script("dot", toy, map[string]any{"weights": "./folder-a/file-a", "aux": "/elsewhere/folder-a/deep/file-b.gguf"})
	script("text", strings.Replace(toy, `req.options["weights"]`, `"folder-a/deep/file-b.gguf"`, 1), nil)
	script("planned", computedName, map[string]any{"base": "folder-b/file-c"})
	bad := map[string]string{
		"absolute": filepath.ToSlash(filepath.Join(out, "file-o")),
		"inside":   filepath.ToSlash(filepath.Join(se.dir, "folder-b", "unnamed.gguf")),
		"leaves":   filepath.ToSlash(up),
		"dots":     "folder-a/../folder-b/file-a",
		"hidden":   ".folder-h/file-h",
		"folder":   "folder-a",
		"none":     "folder-a/file-n",
	}
	want := map[string]string{"folder-a/file-a": `["dot","opt"]`, "folder-a/deep/file-b.gguf": `["dot","text"]`, "command:planned": `["planned"]`}
	for id, p := range bad {
		script(id, toy, map[string]any{"weights": p})
		want["command:"+id] = `["` + id + `"]`
	}
	check := func(when string) map[string]map[string]any {
		t.Helper()
		ids, by := se.catalogOf()
		for key, w := range want {
			if got := engToJSON(ids[key]); got != w {
				t.Errorf("%s: %s lists %s, want %s", when, key, got, w)
			}
		}
		if len(ids) != len(want) {
			t.Errorf("%s: entries %v, want %v", when, ids, want)
		}
		se.agree(when)
		return by
	}
	if e := check("not loaded")["folder-a/file-a"]; e["exists"] != true || e["size_bytes"] != 7.0 || e["file"] != "folder-a/file-a" {
		t.Errorf("folder-a/file-a: %v", e)
	}

	// what the path rule refuses is not looked at, wherever it leads
	u := modelFileUse{root: se.dir, stat: func(p string) (os.FileInfo, error) {
		t.Errorf("looked at %s", p)
		return os.Stat(p)
	}}
	for _, id := range []string{"absolute", "inside", "leaves", "dots", "hidden"} {
		if u.at(bad[id]) != nil {
			t.Errorf("%s: %s is a file of the models folder", id, bad[id])
		}
	}

	se.load("planned")
	eventually(t, "the planned file is listed", func() bool {
		ids, _ := se.catalogOf()
		return engToJSON(ids["folder-b/file-c.gguf"]) == `["planned"]`
	})

	// the file goes: no entry says it is missing, the profile has its own again
	if err := os.Remove(filepath.Join(se.dir, "folder-a", "deep", "file-b.gguf")); err != nil {
		t.Fatal(err)
	}
	se.api.catalogDirty(false)
	ids, _ := se.catalogOf()
	if _, on := ids["folder-a/deep/file-b.gguf"]; on || engToJSON(ids["command:text"]) != `["text"]` {
		t.Errorf("once the file is gone: %v", ids)
	}
}

// A script profile's need is the same figure before and after its load, in
// its row and as its file's need. POST /api/plan does not carry it.
func TestCatalog_LoadedScriptProfileKeepsItsNeed(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.script("m", `engine("toy")`, nil)
	needs := func() string {
		_, by := se.catalogOf()
		e := by["w.gguf"]
		p := jmap(jlist(e["profiles"])[0])
		return strings.ReplaceAll(engToJSON([]any{e["state"], p["needs_mib"], p["needs_basis"], p["needs_measured"], p["needs_written"], jmap(e["fit"])["need_mib"], jmap(e["fit"])["basis"]}), `\u0027`, `'`)
	}
	const figures = `1010,"the script's plan",true,false,1010,"configured"]`
	if got := needs(); got != `["not_loaded",`+figures {
		t.Fatalf("not loaded: %s", got)
	}
	se.load("m")
	eventually(t, "m is ready", func() bool { return strings.HasPrefix(needs(), `["ready"`) })
	if got := needs(); got != `["ready",`+figures {
		t.Errorf("loaded: %s", got)
	}
	st, m := se.cdo("POST", "/api/plan", `{"model":"m"}`, nil)
	if _, on := m["loaded_need_mib"]; st != 200 || on || m["action"] != "serve" {
		t.Errorf("plan: %d %v", st, m)
	}
}

// A script that puts the name together is under the file while its plan says
// so, as the delete is refused while it is loaded.
func TestCatalog_ScriptProfileUnderItsPlannedFile(t *testing.T) {
	se := newScriptDelEnv(t)
	se.file("w.gguf", "GGUF-weights")
	se.profile("c", map[string]any{"kind": "script", "script": computedName, "options": map[string]any{"base": "w"}})
	if ids, _ := se.catalogOf(); len(ids["w.gguf"]) != 0 || engToJSON(ids["command:c"]) != `["c"]` {
		t.Fatalf("not loaded: %v", ids)
	}
	se.load("c")
	se.refused(dryDelete, "c is ready")
	eventually(t, "c is listed under w.gguf", func() bool {
		ids, by := se.catalogOf()
		_, own := ids["command:c"]
		return engToJSON(ids["w.gguf"]) == `["c"]` && !own && by["w.gguf"]["state"] == "ready"
	})
}

// The join: a script profile of two files is under both with its instances;
// its loads, benchmarks and measurements are the first file's.
func TestModelCatalogScriptProfile(t *testing.T) {
	in := catalogFixture()
	in.Now = time.UnixMilli(6000)
	in.Profiles = append(in.Profiles, map[string]any{"id": "s", "kind": "script", "model": "", "needs_mib": 7000.0, "needs_basis": "measured", "plan": map[string]any{"would_start": true}},
		map[string]any{"id": "alone", "kind": "script", "model": "", "plan": map[string]any{"would_start": true}})
	in.ScriptFiles = map[string][]string{"s": {"gemma.gguf", "unused-3b-Q4_K_M.gguf"}}
	in.Status["instances"] = append(jlist(in.Status["instances"]),
		map[string]any{"profile": "s", "state": "ready", "nodes": []any{map[string]any{"id": "aa:01"}}},
		map[string]any{"profile": "s@e2", "scope": "e2", "production": "s", "state": "ready", "nodes": []any{map[string]any{"id": "aa:01"}}})
	in.Events = append(in.Events, in.Events[4])
	in.Events[len(in.Events)-1].Profile, in.Events[len(in.Events)-1].ModelFile = "s", ""
	by := map[string]map[string]any{}
	before := BuildModelCatalog(catalogFixture(), "gemma.gguf")[0]
	for _, m := range BuildModelCatalog(in, "") {
		by[m["key"].(string)] = m
	}
	g, u := by["gemma.gguf"], by["unused-3b-Q4_K_M.gguf"]
	if g["profile_count"] != 3 || u["profile_count"] != 1 || by["command:s"] != nil || by["command:alone"] == nil || by["command:whisper"] == nil {
		t.Errorf("entries: gemma %v, unused %v, %v", g["profile_count"], u["profile_count"], by)
	}
	if n, m := jlist(g["instances"]), jlist(u["instances"]); len(n) != 4 || len(m) != 2 || u["state"] != "ready" {
		t.Errorf("instances: %v and %v", n, m)
	}
	count := func(m map[string]any) int { return jmap(m["loads"])["count"].(int) }
	// the need counts once, for the first file; both show it at the profile
	if fit := jmap(u["fit"]); fit["need_mib"] != nil {
		t.Errorf("the second file has a need of its own: %v", fit)
	}
	if p := u["profiles"].([]map[string]any)[0]; p["id"] != "s" || p["needs_mib"] != 7000.0 {
		t.Errorf("the profile under its second file: %v", p)
	}
	in.ScriptFiles["s"], in.Events = []string{"unused-3b-Q4_K_M.gguf", "gemma.gguf"}, nil // no load measured it
	if fit := jmap(BuildModelCatalog(in, "unused-3b-Q4_K_M.gguf")[0]["fit"]); fit["need_mib"] != 7000.0 {
		t.Errorf("the first file's need: %v", fit)
	}
	if count(g) != count(before)+1 || count(u) != 0 {
		t.Errorf("loads: gemma %d (before %d), unused %d", count(g), count(before), count(u))
	}
}
