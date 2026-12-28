package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

func TestEngineBuild_Scopes(t *testing.T) {
	if routeScopes["GET /api/engines/{engine}/{build}"] != access.Observe || routeScopes["PATCH /api/engines/{engine}/{build}"] != access.Settings {
		t.Fatal("scopes")
	}
}

// engineAudit is the engines section of the audit log, oldest first.
func engineAudit(t *testing.T, e *env) []map[string]any {
	t.Helper()
	_, m := e.cdo("GET", "/api/audit?section=engines&order=asc&limit=500", "", nil)
	var out []map[string]any
	for _, en := range m["entries"].([]any) {
		out = append(out, en.(map[string]any))
	}
	return out
}

func auditPart(en map[string]any, part string) map[string]any {
	m, _ := en[part].(map[string]any)
	return m
}

// GET one build: its files with sizes and sha256, the digests, labels,
// active or not, and the script profiles whose engines field pins it.
func TestEngineBuild_ReadOne(t *testing.T) {
	e, d := engineEnv(t) // alpha b1 (active), b2
	pin := func(id, build string) {
		b, _ := json.Marshal(map[string]any{"id": id, "kind": "script", "script": "def plan(req, fleet):\n    fail(\"x\")\n", "engines": map[string]string{"alpha": build}})
		if st, m := e.cdo("POST", "/api/config/profiles", string(b), nil); st != 201 {
			t.Fatalf("profile %s: %d %v", id, st, m)
		}
	}
	pin("twin-b", "b2")
	pin("twin-a", "b2")
	pin("other", "b1")
	st, m := e.cdo("GET", "/api/engines/alpha/b2", "", nil)
	if st != 200 {
		t.Fatalf("%d %v", st, m)
	}
	p, _ := d.Get(enginestore.Ref{Engine: "alpha", Build: "b2"})
	plats := m["platforms"].([]any)
	plat := plats[0].(map[string]any)
	files := plat["files"].([]any)
	first := files[0].(map[string]any)
	pd, _ := enginestore.PlatformDigest(p, "linux-x86_64-cuda")
	if m["digest"] != enginestore.BuildDigest(p) || m["active"] != false || m["runtime"] != "program" || len(plats) != 1 ||
		plat["platform"] != "linux-x86_64-cuda" || plat["digest"] != pd || len(files) != 2 ||
		first["path"] != "data/extra.bin" || first["size"] != float64(5) || first["sha256"] != engineSum([]byte("extra")) {
		t.Fatalf("build: %v", m)
	}
	if engToJSON(m["pinned_by"]) != `["twin-a","twin-b"]` || engToJSON(m["tags"]) != `[]` || engToJSON(m["tools"]) != `[]` || engToJSON(m["lib"]) != `[]` {
		t.Fatalf("pins, labels, tools, lib: %v", m)
	}
	if _, m := e.cdo("GET", "/api/engines/alpha/b1", "", nil); m["active"] != true || engToJSON(m["pinned_by"]) != `["other"]` {
		t.Fatalf("b1: %v", m)
	}
	for _, path := range []string{"/api/engines/alpha/zzz", "/api/engines/nope/b1"} {
		if st, _ := e.cdo("GET", path, "", nil); st != 404 {
			t.Errorf("%s: %d", path, st)
		}
	}
	// the list shows the same digests
	_, lm := e.cdo("GET", "/api/engines", "", nil)
	b2 := lm["engines"].([]any)[0].(map[string]any)["builds"].([]any)[1].(map[string]any)
	if b2["build"] != "b2" || b2["digest"] != enginestore.BuildDigest(p) ||
		b2["platform_digests"].(map[string]any)["linux-x86_64-cuda"] != pd {
		t.Fatalf("list: %v", b2)
	}
}

// Tags and a note: set through PATCH, shown in the list and the build,
// filtered by ?tag=, audited; refused when invalid. They work with
// engine_import off, as activation does.
func TestEngineBuild_Labels(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	for _, b := range []string{"b1", "b2"} {
		if _, err := d.Import(enginePkg(t, "alpha", b)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Import(enginePkg(t, "beta", "v1")); err != nil {
		t.Fatal(err)
	}
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d; o.keyExpiryEvery = -1; o.EngineImport.Off = true })

	st, m := e.cdo("PATCH", "/api/engines/alpha/b1", `{"add":["stable","canary"],"note":"good on every node","comment":"after the canary"}`, nil)
	if st != 200 || engToJSON(m["tags"]) != `["canary","stable"]` || m["note"] != "good on every node" || m["digest"] == "" {
		t.Fatalf("patch: %d %v", st, m)
	}
	if st, m := e.cdo("PATCH", "/api/engines/beta/v1", `{"tags":["stable"]}`, nil); st != 200 || engToJSON(m["tags"]) != `["stable"]` {
		t.Fatalf("patch beta: %d %v", st, m)
	}
	if st, m := e.cdo("PATCH", "/api/engines/alpha/b1", `{"remove":["canary"],"add":["old"]}`, nil); st != 200 || engToJSON(m["tags"]) != `["old","stable"]` || m["note"] != "good on every node" {
		t.Fatalf("patch -canary +old: %d %v", st, m)
	}
	// the list: tags per build; ?tag= keeps only builds that carry it
	_, lm := e.cdo("GET", "/api/engines", "", nil)
	if !strings.Contains(engToJSON(lm), `"tags":["old","stable"]`) || !strings.Contains(engToJSON(lm), `"note":"good on every node"`) {
		t.Fatalf("list: %v", lm)
	}
	_, lm = e.cdo("GET", "/api/engines?tag=stable", "", nil)
	var got []string
	for _, ev := range lm["engines"].([]any) {
		for _, b := range ev.(map[string]any)["builds"].([]any) {
			got = append(got, ev.(map[string]any)["engine"].(string)+"/"+b.(map[string]any)["build"].(string))
		}
	}
	if strings.Join(got, ",") != "alpha/b1,beta/v1" {
		t.Fatalf("?tag=stable: %v", got)
	}
	if _, lm = e.cdo("GET", "/api/engines?tag=none-has-it", "", nil); engToJSON(lm["engines"]) != `[]` {
		t.Fatalf("?tag= nobody has: %v", lm)
	}
	if st, _ := e.cdo("GET", "/api/engines?tag=NOPE", "", nil); st != 400 {
		t.Fatalf("?tag= invalid: %d", st)
	}
	if _, m := e.cdo("GET", "/api/engines/alpha/b1", "", nil); engToJSON(m["tags"]) != `["old","stable"]` || m["note"] != "good on every node" {
		t.Fatalf("one build: %v", m)
	}
	// refused: nothing changes
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/api/engines/alpha/b1", `{"add":["Stable"]}`, 400},
		{"/api/engines/alpha/b1", `{"note":"two\nlines"}`, 400},
		{"/api/engines/alpha/b1", `{"note":"` + strings.Repeat("x", 201) + `"}`, 400},
		{"/api/engines/alpha/b1", `{"tag":["x"]}`, 400},
		{"/api/engines/alpha/b1", `{}`, 400},
		{"/api/engines/alpha/b1", `[`, 400},
		{"/api/engines/alpha/zzz", `{"add":["x"]}`, 404},
	} {
		if st, m := e.cdo("PATCH", c.path, c.body, nil); st != c.want {
			t.Errorf("%s %s: %d %v, want %d", c.path, c.body, st, m, c.want)
		}
	}
	if _, m := e.cdo("GET", "/api/engines/alpha/b1", "", nil); engToJSON(m["tags"]) != `["old","stable"]` {
		t.Fatalf("a refused patch changed the tags: %v", m)
	}
	// clear the note
	if st, m := e.cdo("PATCH", "/api/engines/alpha/b1", `{"note":""}`, nil); st != 200 || m["note"] != "" || m["changed"] != true {
		t.Fatalf("clear note: %d %v", st, m)
	}
	// edits that change nothing are answered with changed false and not audited
	for _, body := range []string{`{"add":[]}`, `{"add":["old"]}`, `{"remove":["never-set"]}`, `{"note":""}`, `{"tags":["stable","old"]}`} {
		if st, m := e.cdo("PATCH", "/api/engines/alpha/b1", body, nil); st != 200 || m["changed"] != false {
			t.Errorf("no-op %s: %d %v", body, st, m)
		}
	}
	// audited: three label changes on alpha/b1 with before, after and the digest
	var entries []map[string]any
	for _, en := range engineAudit(t, e) {
		if en["target"] == "engine:alpha/b1" {
			entries = append(entries, en)
		}
	}
	if len(entries) != 3 || entries[0]["comment"] != "after the canary" || engToJSON(auditPart(entries[0], "before")["tags"]) != `[]` ||
		engToJSON(auditPart(entries[0], "after")["tags"]) != `["canary","stable"]` || auditPart(entries[0], "after")["digest"] == "" ||
		engToJSON(auditPart(entries[1], "before")["tags"]) != `["canary","stable"]` || auditPart(entries[2], "after")["note"] != "" {
		t.Fatalf("audit: %v", entries)
	}
}

// A build removed and imported again under the same name with other bytes
// is visible in the audit trail: the two imports carry different digests,
// and the removal records the digest of what it removed.
func TestEngineBuild_SameNameOtherBytesInTheAudit(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d; o.keyExpiryEvery = -1 })
	imp := func(build, content string) map[string]any {
		t.Helper()
		st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", build, "linux-amd64-vulkan", content)), nil)
		if st != 201 {
			t.Fatalf("import %s: %d %v", build, st, m)
		}
		return m
	}
	first := imp("v1", "the first bytes")
	imp("v2", "another build")
	for _, b := range []string{"v1", "v2"} { // an import never activates
		if st, m := e.cdo("POST", "/api/engines/gamma/active", `{"build":"`+b+`"}`, nil); st != 200 {
			t.Fatalf("activate %s: %d %v", b, st, m)
		}
	}
	if st, m := e.cdo("DELETE", "/api/engines/gamma/v1", "", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, m)
	}
	second := imp("v1", "other bytes, same name")
	if first["digest"] == "" || first["digest"] == second["digest"] {
		t.Fatalf("import answers: %v / %v", first["digest"], second["digest"])
	}

	var imports []map[string]any
	var removal, activation map[string]any
	for _, en := range engineAudit(t, e) {
		switch {
		case en["action"] == "import" && en["target"] == "engine:gamma/v1":
			imports = append(imports, en)
		case en["action"] == "delete" && en["target"] == "engine:gamma/v1":
			removal = en
		case en["action"] == "update" && en["target"] == "engine:gamma":
			activation = en // the last: v1 to v2
		}
	}
	if len(imports) != 2 {
		t.Fatalf("imports of gamma/v1: %v", imports)
	}
	a, b := auditPart(imports[0], "after"), auditPart(imports[1], "after")
	if a["digest"] != first["digest"] || b["digest"] != second["digest"] || a["digest"] == b["digest"] {
		t.Fatalf("the two import entries: %v / %v", a["digest"], b["digest"])
	}
	pa, _ := a["platform_digests"].(map[string]any)
	pb, _ := b["platform_digests"].(map[string]any)
	if pa["linux-amd64-vulkan"] == nil || pa["linux-amd64-vulkan"] == pb["linux-amd64-vulkan"] {
		t.Fatalf("platform digests: %v / %v", pa, pb)
	}
	if removal == nil || auditPart(removal, "before")["digest"] != first["digest"] {
		t.Fatalf("removal: %v", removal)
	}
	if activation == nil || auditPart(activation, "after")["digest"] == "" || auditPart(activation, "after")["build"] != "v2" ||
		auditPart(activation, "before")["build"] != "v1" || auditPart(activation, "before")["digest"] != first["digest"] {
		t.Fatalf("activation: %v", activation)
	}
}

// A merge's audit entry carries the build's digest after the merge, and
// the per-platform digest of a platform it did not touch stays the same.
func TestEngineBuild_MergeDigestInTheAudit(t *testing.T) {
	d := enginestore.Open(t.TempDir())
	e, _, _ := cfgEnvWith(t, func(o *Options) { o.Engines = d; o.keyExpiryEvery = -1 })
	if st, m := e.bdo("POST", "/api/engines/import", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-vulkan", "vk")), nil); st != 201 {
		t.Fatalf("import: %d %v", st, m)
	}
	if st, m := e.cdo("PATCH", "/api/engines/gamma/v1", `{"add":["stable"]}`, nil); st != 200 {
		t.Fatalf("tag: %d %v", st, m)
	}
	st, m := e.bdo("POST", "/api/engines/import?merge=platform", packArchive(t, platformPkg(t, "gamma", "v1", "linux-amd64-cuda", "cu")), nil)
	if st != 200 || engToJSON(m["added"]) != `["linux-amd64-cuda"]` {
		t.Fatalf("merge: %d %v", st, m)
	}
	var entries []map[string]any
	for _, en := range engineAudit(t, e) {
		if en["action"] == "import" {
			entries = append(entries, auditPart(en, "after"))
		}
	}
	if len(entries) != 2 || entries[0]["digest"] == entries[1]["digest"] {
		t.Fatalf("entries: %v", entries)
	}
	p0, p1 := entries[0]["platform_digests"].(map[string]any), entries[1]["platform_digests"].(map[string]any)
	if p0["linux-amd64-vulkan"] != p1["linux-amd64-vulkan"] || p1["linux-amd64-cuda"] == nil {
		t.Fatalf("platform digests %v / %v", p0, p1)
	}
	// the merge says it carried the labels over to the new digest
	if engToJSON(entries[1]["labels_carried"]) != `{"tags":["stable"]}` || entries[0]["labels_carried"] != nil {
		t.Fatalf("labels_carried: %v / %v", entries[0]["labels_carried"], entries[1]["labels_carried"])
	}
	if _, m := e.cdo("GET", "/api/engines/gamma/v1", "", nil); engToJSON(m["tags"]) != `["stable"]` {
		t.Fatalf("the merged build lost its tags: %v", m)
	}
}
