package api

import "testing"

// engine_settings through the settings API: PUT (wrapped with a comment, or
// the bare map), GET of the section and of the whole configuration, the
// audit entry, the export, and a refused shape with nothing written.
func TestEngineSettingsAPI(t *testing.T) {
	e, _, _ := cfgEnv(t)
	st, m := e.cdo("GET", "/api/config/engine-settings", "", nil)
	if es, ok := m["engine_settings"].(map[string]any); st != 200 || !ok || len(es) != 0 {
		t.Fatalf("empty section: %d %v", st, m)
	}
	st, m = e.cdo("PUT", "/api/config/engine-settings", `{"engine_settings":{"llama":{"cache_ram_mib":2048,"host_no_mmap":true}},"comment":"move the twin's CL"}`, map[string]string{"X-Actor": "alex"})
	if st != 200 || m["revision"] != float64(1) {
		t.Fatalf("PUT: %d %v", st, m)
	}
	st, m = e.cdo("PUT", "/api/config/engine-settings", `{"llama":{"cache_ram_mib":4096,"host_no_mmap":true}}`, nil)
	if st != 200 || m["revision"] != float64(2) {
		t.Fatalf("PUT bare map: %d %v", st, m)
	}
	st, m = e.cdo("GET", "/api/config/engine-settings", "", nil)
	if st != 200 || m["revision"] != float64(2) || m["engine_settings"].(map[string]any)["llama"].(map[string]any)["cache_ram_mib"] != float64(4096) {
		t.Fatalf("GET: %d %v", st, m)
	}
	if _, m = e.cdo("GET", "/api/config", "", nil); m["engine_settings"].(map[string]any)["llama"] == nil {
		t.Fatalf("GET /api/config: %v", m["engine_settings"])
	}
	if _, m = e.cdo("GET", "/api/config/export", "", nil); m["engine_settings"].(map[string]any)["llama"] == nil {
		t.Fatalf("export: %v", m["engine_settings"])
	}
	st, m = e.cdo("GET", "/api/audit?section=engine_settings&order=asc", "", nil)
	es, _ := m["entries"].([]any)
	if st != 200 || len(es) != 2 {
		t.Fatalf("audit: %d %v", st, m)
	}
	first := es[0].(map[string]any)
	if first["target"] != "llama" || first["actor"] != "alex" || first["comment"] != "move the twin's CL" || first["action"] != "create" {
		t.Fatalf("audit entry %v", first)
	}
	st, m = e.cdo("PUT", "/api/config/engine-settings", `{"llama":{"k":[1]}}`, nil)
	if st == 200 {
		t.Fatalf("a list value accepted: %d %v", st, m)
	}
	if _, m = e.cdo("GET", "/api/config/engine-settings", "", nil); m["revision"] != float64(2) {
		t.Fatalf("a refused write made a revision: %v", m)
	}
}
