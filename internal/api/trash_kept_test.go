package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgsvc"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// A stored built-in profile goes to the trash with its file; a script
// profile takes over its alias; the file is restored with rename_taken. The
// stored text cannot lose the alias, so the profile is held back, and the
// configuration stays one that can be read, written and started from.
func TestModelTrash_KeptProfileWhoseAliasIsTaken(t *testing.T) {
	te := trashFiles(t)
	h := map[string]string{"X-Comment": "x"}
	if st, m := te.cdo("POST", "/api/config/profiles", cmdProfile("c", 100), h); st != 201 {
		t.Fatalf("a first profile: %d %v", st, m)
	}
	rev, err := te.cs.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	old := &config.ProfileSpec{}
	const text = `{"model":"a.gguf","ctx":4096,"aliases":["old-name"]}`
	if err := json.Unmarshal([]byte(text), old); err != nil {
		t.Fatal(err)
	}
	rev.Doc.Profiles["old"] = old
	n, _, err := te.cs.Commit(context.Background(), cfgstore.Change{Doc: rev.Doc})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := te.svc.Rollback(context.Background(), cfgsvc.WriteOpts{}, n); err != nil {
		t.Fatal(err)
	}
	st, m := te.cdo("POST", "/api/models/delete/a.gguf", `{"comment":"x"}`, trashUI)
	if st != 200 || listLen(m["profiles_removed"]) != 1 {
		t.Fatalf("delete: %d %v", st, m)
	}
	id := m["trash_id"].(string)
	if st, m := te.cdo("POST", "/api/config/profiles", `{"id":"s","kind":"script","aliases":["old-name"],"script":"`+answerScript+`"}`, h); st != 201 {
		t.Fatalf("the script profile: %d %v", st, m)
	}
	st, m = te.cdo("POST", "/api/models/trash/"+id+"/restore", `{"comment":"x","rename_taken":true}`, trashUI)
	if st != 200 || !te.has("a.gguf") || listLen(m["profiles_restored"]) != 0 || listLen(m["aliases_dropped"]) != 0 || listLen(m["held_back"]) != 1 ||
		!strings.Contains(string(must(json.Marshal(m["held_back"]))), "old-name") {
		t.Fatalf("restore: %d %v", st, m)
	}
	if st, m := te.cdo("PATCH", "/api/config/settings", `{"queue_timeout":"70s"}`, h); st != 200 {
		t.Fatalf("the next write: %d %v", st, m)
	}
	if err := cfgsvc.New(context.Background(), cfgsvc.Options{Store: te.cs, Boot: config.Bootstrap{ModelsDir: te.dir}}).LoadError(); err != "" {
		t.Fatalf("the next start: %s", err)
	}
	// once the name is free the profile comes back as it was stored
	if st, m := te.cdo("DELETE", "/api/config/profiles/s", "", h); st != 200 {
		t.Fatalf("delete s: %d %v", st, m)
	}
	if st, m = te.cdo("POST", "/api/models/trash/"+id+"/restore", `{"comment":"x"}`, trashUI); st != 200 || listLen(m["profiles_restored"]) != 1 {
		t.Fatalf("restore again: %d %v", st, m)
	}
	if b := string(must(json.Marshal(te.svc.Document().Profiles["old"]))); b != text {
		t.Fatalf("stored %s", b)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
