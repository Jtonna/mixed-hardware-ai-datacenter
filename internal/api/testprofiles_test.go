package api

import (
	"context"
	"reflect"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgsvc"
)

// The same list without model files: the generated and the marked profiles,
// their reasons and shown names, and a promote.
func TestTestProfilesRoute_Commands(t *testing.T) {
	e, svc, _ := cfgEnv(t)
	doc := svc.Document()
	for id, more := range map[string]string{"bench-model-a": `"generated":true`, "model-b": `"stage":"test","display_name":"Trial"`, "model-a": `"description":"in use"`} {
		p, err := cfgsvc.ParseProfile([]byte(cmdProfile("", 100, more)))
		if err != nil {
			t.Fatal(err)
		}
		doc.Profiles[id] = p
	}
	if _, err := svc.Import(context.Background(), cfgsvc.WriteOpts{Origin: audit.Origin{Source: audit.SourceUI, Actor: "t", Comment: "x"}}, doc, true); err != nil {
		t.Fatal(err)
	}
	read := func() (map[string]any, map[string]map[string]any) {
		t.Helper()
		m := getJSONBody(t, e, "/api/profiles/test")
		rows := map[string]map[string]any{}
		for _, p := range m["profiles"].([]any) {
			rows[p.(map[string]any)["id"].(string)] = p.(map[string]any)
		}
		return m, rows
	}
	m, rows := read()
	if m["count"] != 2.0 || m["production_count"] != 1.0 || len(rows) != 2 {
		t.Fatalf("%v", m)
	}
	if r := rows["bench-model-a"]; r["reason"] != "generated" || r["shown_name"] != "TEST - bench-model-a" {
		t.Fatalf("generated %v", r)
	}
	if r := rows["model-b"]; r["reason"] != "marked" || r["shown_name"] != "TEST - Trial" {
		t.Fatalf("marked %v", r)
	}
	if !reflect.DeepEqual(m["reasons"], map[string]any{"generated": 1.0, "marked": 1.0}) {
		t.Fatalf("reasons %v", m["reasons"])
	}
	if st, m := e.cdo("POST", "/api/config/profiles/model-b/promote", `{"comment":"in use"}`, nil); st != 200 {
		t.Fatalf("promote %d %v", st, m)
	}
	if m, _ := read(); m["count"] != 1.0 || m["production_count"] != 2.0 {
		t.Fatalf("after the promote %v", m)
	}
}
