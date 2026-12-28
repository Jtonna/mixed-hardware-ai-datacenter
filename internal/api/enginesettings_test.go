package api

import (
	"encoding/json"
	"testing"
)

// engine_settings through the API: read-only on its own route (no PUT),
// changed by export, edit and import with If-Match, audited per engine
// with the import's actor and comment; a bad shape is refused at import
// with nothing written.
func TestEngineSettingsAPI(t *testing.T) {
	e, _, _ := cfgEnv(t)
	st, m := e.cdo("GET", "/api/config/engine-settings", "", nil)
	if es, ok := m["engine_settings"].(map[string]any); st != 200 || !ok || len(es) != 0 {
		t.Fatalf("empty section: %d %v", st, m)
	}
	if st, _ := e.cdo("PUT", "/api/config/engine-settings", `{"llama":{"cache_ram_mib":1}}`, nil); st != 405 && st != 404 {
		t.Fatalf("PUT /api/config/engine-settings answered %d: the section must be read-only here", st)
	}
	if st, mm := e.cdo("POST", "/api/config/profiles", newProfile, nil); st != 201 { // revision 1
		t.Fatalf("%d %v", st, mm)
	}
	importWith := func(es string, ifMatch string, comment string) (int, map[string]any) {
		_, exp := e.cdo("GET", "/api/config/export", "", nil)
		var sec any
		_ = json.Unmarshal([]byte(es), &sec)
		exp["engine_settings"] = sec
		b, _ := json.Marshal(exp)
		return e.cdo("POST", "/api/config/import?replace=1", string(b), map[string]string{"If-Match": ifMatch, "X-Actor": "alex", "X-Comment": comment})
	}
	if st, mm := importWith(`{"llama":{"cache_ram_mib":2048,"host_no_mmap":true}}`, "0", "stale"); st != 409 && st != 412 {
		t.Fatalf("an import on a stale If-Match was accepted: %d %v", st, mm)
	}
	if st, mm := importWith(`{"llama":{"cache_ram_mib":2048,"host_no_mmap":true}}`, "1", "move the twin's CL"); st != 200 || mm["revision"] != float64(2) {
		t.Fatalf("import: %d %v", st, mm)
	}
	st, m = e.cdo("GET", "/api/config/engine-settings", "", nil)
	if st != 200 || m["revision"] != float64(2) || m["engine_settings"].(map[string]any)["llama"].(map[string]any)["cache_ram_mib"] != float64(2048) {
		t.Fatalf("GET: %d %v", st, m)
	}
	if _, m = e.cdo("GET", "/api/config", "", nil); m["engine_settings"].(map[string]any)["llama"] == nil || m["profiles"].(map[string]any)["p1"] == nil {
		t.Fatalf("GET /api/config: %v", m["engine_settings"])
	}
	st, m = e.cdo("GET", "/api/audit?section=engine_settings&order=asc", "", nil)
	es, _ := m["entries"].([]any)
	if st != 200 || len(es) != 1 {
		t.Fatalf("audit: %d %v", st, m)
	}
	first := es[0].(map[string]any)
	if first["target"] != "llama" || first["actor"] != "alex" || first["comment"] != "move the twin's CL" || first["action"] != "import" {
		t.Fatalf("audit entry %v", first)
	}
	if st, mm := importWith(`{"llama":{"k":[1]}}`, "2", "bad"); st == 200 {
		t.Fatalf("a list value accepted: %d %v", st, mm)
	}
	if _, m = e.cdo("GET", "/api/config/engine-settings", "", nil); m["revision"] != float64(2) {
		t.Fatalf("a refused import made a revision: %v", m)
	}
}
