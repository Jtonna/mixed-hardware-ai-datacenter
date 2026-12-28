package cfgsvc

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
)

// engine_settings is revisioned and audited like any other section: a
// change makes a revision, one audit entry per engine, a change event and
// an applied snapshot; an invalid one writes nothing; rollback restores it.
func TestEngineSettingsRevisionsAndAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	res, err := e.svc.SetEngineSettings(ctx, ui("alex"), map[string]map[string]any{"llama": {"cache_ram_mib": 2048.0, "host_no_mmap": true}})
	if err != nil || res.Revision != 1 || !res.Changed || len(res.AuditEntryIDs) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if len(e.applied) != 1 || e.applied[0].EngineSettings["llama"]["cache_ram_mib"] != int64(2048) {
		t.Fatalf("not applied: %+v", e.applied)
	}
	if v := e.svc.View(); v.EngineSettings["llama"]["host_no_mmap"] != true {
		t.Fatalf("view %+v", v.EngineSettings)
	}
	res, err = e.svc.SetEngineSettings(ctx, ui("alex"), map[string]map[string]any{"llama": {"cache_ram_mib": 4096.0, "host_no_mmap": true}, "images": {"steps": 4.0}})
	if err != nil || res.Revision != 2 || len(res.AuditEntryIDs) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	found := false
	for _, d := range res.Diff {
		if d.Path == "engine_settings.llama.cache_ram_mib" && d.Old == float64(2048) && d.New == float64(4096) {
			found = true
		}
	}
	if !found {
		t.Fatalf("diff %+v", res.Diff)
	}
	es, total, err := e.cs.Query(ctx, cfgstore.Filter{Section: "engine_settings", Target: "llama", Ascending: true})
	if err != nil || total != 2 || es[0].Action != "create" || es[1].Action != "update" || es[1].Actor != "alex" || es[1].Revision != 2 {
		t.Fatalf("%+v %v", es, err)
	}
	if len(e.events) != 2 || e.events[0].Section != "engine_settings" || e.events[0].Target != "llama" {
		t.Fatalf("events %+v", e.events)
	}
	// an unchanged write makes no revision
	if res, _ := e.svc.SetEngineSettings(ctx, ui("alex"), map[string]map[string]any{"llama": {"cache_ram_mib": 4096.0, "host_no_mmap": true}, "images": {"steps": 4.0}}); res.Changed {
		t.Fatalf("no-op wrote a revision: %+v", res)
	}
	// invalid: nothing written
	_, err = e.svc.SetEngineSettings(ctx, ui("x"), map[string]map[string]any{"llama": {"k": []any{1.0}}})
	var ve *ValidationError
	if !errors.As(err, &ve) || e.svc.Revision() != 2 {
		t.Fatalf("a list value accepted: %v (revision %d)", err, e.svc.Revision())
	}
	// rollback restores the section
	if _, err := e.svc.Rollback(ctx, ui("alex"), 1); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{"llama": {"cache_ram_mib": int64(2048), "host_no_mmap": true}}
	if got := e.svc.Config().EngineSettings; !reflect.DeepEqual(got, want) {
		t.Fatalf("after rollback %#v", got)
	}
}
