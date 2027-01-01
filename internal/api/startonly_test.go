package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/mcpserver"
)

// Settings that name a program can only be set in the start configuration:
// every route and MCP tool that writes the configuration leaves them as they
// are (cfgsvc/startonly_test.go has the rule itself). server_bin, which
// named one too, is retired: a write of it is refused, an import leaves it out.
func TestStartOnlySettingsOverTheAPI(t *testing.T) {
	e, svc, _ := cfgEnv(t)
	h := mcpserver.New(e.api, mcpserver.Options{Version: "test"})
	inForce := func(after string) {
		t.Helper()
		st, m := e.cdo("GET", "/api/config/settings", "", nil)
		s, _ := m["settings"].(map[string]any)
		if s == nil {
			s = m
		}
		c := svc.Config()
		if st != 200 || s["local_probe_cmd"] != config.DefaultLocalProbeCmd || c.LocalProbeCmd != config.DefaultLocalProbeCmd {
			t.Errorf("after %s: %d %v, in force %q", after, st, s["local_probe_cmd"], c.LocalProbeCmd)
		}
	}
	for _, k := range []string{"local_probe_cmd", "server_bin"} {
		for _, q := range []string{"", "?dry_run=1", "?force=1"} {
			st, m := e.cdo("PATCH", "/api/config/settings"+q, `{"`+k+`":"other"}`, nil)
			if b, _ := json.Marshal(m); st != 400 || !strings.Contains(string(b), k) {
				t.Errorf("PATCH %s%s: %d %s", k, q, st, b)
			}
		}
		if o := mcpTool(t, h, "update_settings", `{"settings":{"`+k+`":"other"}}`); !o.IsError || !strings.Contains(o.Text, k) {
			t.Errorf("update_settings %s: %+v", k, o)
		}
		inForce("a write of " + k)
	}
	if _, m := e.cdo("GET", "/api/config/settings", "", nil); strings.Contains(string(rawJSON(m)), "server_bin") {
		t.Error("the retired server_bin reads back")
	}
	if st, m := e.cdo("PATCH", "/api/config/settings", `{"local_probe_cmd":"`+config.DefaultLocalProbeCmd+`","ws_max_clients":9}`, nil); st != 200 {
		t.Errorf("the value in force beside another setting: %d %v", st, m)
	}
	inForce("a write of the value in force")

	// an import with other values, the export after it, a rollback
	_, exp := e.cdo("GET", "/api/config/export", "", nil)
	set := exp["settings"].(map[string]any)
	if _, ok := set["local_probe_cmd"]; ok {
		t.Errorf("the export names local_probe_cmd: %v", set)
	}
	round, _ := json.Marshal(exp)
	set["local_probe_cmd"], set["server_bin"], set["ws_max_clients"] = "other", "other", 7
	b, _ := json.Marshal(exp)
	st, m := e.cdo("POST", "/api/config/import?replace=1", string(b), nil)
	w, _ := json.Marshal(m["warnings"])
	if st != 200 || !strings.Contains(string(w), "local_probe_cmd") || !strings.Contains(string(w), "server_bin is not used any more") || svc.Config().WSMaxClients != 7 {
		t.Errorf("import: %d %v", st, m)
	}
	inForce("an import")
	if st, m := e.cdo("POST", "/api/config/import?replace=1", string(round), nil); st != 200 || len(m["warnings"].([]any)) != 0 || svc.Config().WSMaxClients != 9 {
		t.Errorf("an export does not round-trip: %d %v", st, m)
	}
	if o := mcpTool(t, h, "rollback_config", `{"revision":1,"comment":"back"}`); o.IsError {
		t.Errorf("rollback_config: %s", o.Text)
	}
	inForce("a rollback")
}
