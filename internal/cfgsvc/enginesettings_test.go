package cfgsvc

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// withEngineSettings is the current document with engine_settings es, the
// edit an operator makes to an export before importing it back.
func withEngineSettings(t *testing.T, s *Service, es map[string]map[string]any) *config.Document {
	t.Helper()
	d := s.Document().Clone()
	d.EngineSettings = es
	d.Normalize()
	return d
}

// engine_settings changes by import, revisioned and audited like any
// other section: one audit entry per engine whose settings changed (action
// import), a change event, an applied snapshot; an import of a bad shape
// writes nothing; rollback restores the section.
func TestEngineSettingsImportRevisionsAndAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.svc.CreateProfile(ctx, ui("alex"), "a", llama("a.gguf", 1024)); err != nil { // revision 1
		t.Fatal(err)
	}
	res, err := e.svc.Import(ctx, ui("alex"), withEngineSettings(t, e.svc, map[string]map[string]any{"llama": {"cache_ram_mib": 2048.0, "host_no_mmap": true}}), true)
	if err != nil || res.Revision != 2 || !res.Changed || len(res.AuditEntryIDs) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if last := e.applied[len(e.applied)-1]; last.EngineSettings["llama"]["cache_ram_mib"] != int64(2048) || last.Profiles["a"] == nil {
		t.Fatalf("not applied: %+v", last.EngineSettings)
	}
	if v := e.svc.View(); v.EngineSettings["llama"]["host_no_mmap"] != true {
		t.Fatalf("view %+v", v.EngineSettings)
	}
	res, err = e.svc.Import(ctx, ui("alex"), withEngineSettings(t, e.svc, map[string]map[string]any{"llama": {"cache_ram_mib": 4096.0, "host_no_mmap": true}, "images": {"steps": 4.0}}), true)
	if err != nil || res.Revision != 3 || len(res.AuditEntryIDs) != 2 {
		t.Fatalf("one audit entry per changed engine: %+v %v", res, err)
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
	if err != nil || total != 2 || es[0].Action != "import" || es[1].Action != "import" || es[1].Actor != "alex" || es[1].Revision != 3 {
		t.Fatalf("%+v %v", es, err)
	}
	if _, total, _ := e.cs.Query(ctx, cfgstore.Filter{Section: "engine_settings", Target: "images"}); total != 1 {
		t.Fatalf("images entries %d", total)
	}
	if ev := e.events[1]; ev.Section != "engine_settings" || ev.Target != "llama" {
		t.Fatalf("events %+v", e.events)
	}
	// an unchanged import makes no revision
	if res, _ := e.svc.Import(ctx, ui("alex"), e.svc.Document().Clone(), true); res.Changed {
		t.Fatalf("no-op wrote a revision: %+v", res)
	}
	// a bad shape is refused at import: nothing written
	_, err = e.svc.Import(ctx, ui("x"), withEngineSettings(t, e.svc, map[string]map[string]any{"llama": {"k": []any{1.0}}}), true)
	var ve *ValidationError
	if !errors.As(err, &ve) || e.svc.Revision() != 3 {
		t.Fatalf("a list value accepted: %v (revision %d)", err, e.svc.Revision())
	}
	// rollback restores the section
	if _, err := e.svc.Rollback(ctx, ui("alex"), 2); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{"llama": {"cache_ram_mib": int64(2048), "host_no_mmap": true}}
	if got := e.svc.Config().EngineSettings; !reflect.DeepEqual(got, want) {
		t.Fatalf("after rollback %#v", got)
	}
}
