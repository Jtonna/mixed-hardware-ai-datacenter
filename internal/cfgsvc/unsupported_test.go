package cfgsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/bench"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/cfgstore"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

func scriptSpec() *config.ProfileSpec {
	return &config.ProfileSpec{Kind: "script", Script: "def plan(req, fleet):\n    return None\n"}
}

// kept is a profile as an older version stored it.
func kept(t *testing.T, text string) *config.ProfileSpec {
	t.Helper()
	p := &config.ProfileSpec{}
	if err := json.Unmarshal([]byte(text), p); err != nil || !p.Kept() {
		t.Fatalf("%s: %v, kept %v", text, err, p.Kept())
	}
	return p
}

// oldEnv is a database an older version wrote, opened by this one: n
// built-in profiles (one of a file that is gone, one with an alias, one
// that writes its kind), a script and a command profile.
func oldEnv(t *testing.T, n int) (svc *Service, stored *config.Document) {
	t.Helper()
	ctx := context.Background()
	doc := config.NewDocument()
	for i := range n {
		doc.Profiles[fmt.Sprintf("old-%02d", i)] = llama(fmt.Sprintf("model-%d.gguf", i%7), 4096+i)
	}
	doc.Profiles["old-00"] = llama("gone.gguf", 4096)
	doc.Profiles["old-01"] = kept(t, `{"model":"model-1.gguf","ctx":4097,"needs_mib":100,"aliases":["old-name"]}`)
	doc.Profiles["old-02"] = kept(t, `{"kind":"llama","model":"model-2.gguf","ctx":4098,"needs_mib":100}`)
	doc.Profiles["s"] = scriptSpec()
	doc.Profiles["c"] = &config.ProfileSpec{Kind: "command", Cmd: "serve ${PORT}", NeedsMiB: 100}
	st, err := bench.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cs, err := cfgstore.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cs.Commit(ctx, cfgstore.Change{Doc: doc, Origin: ui("x").Origin}); err != nil {
		t.Fatal(err)
	}
	svc = New(ctx, Options{Store: cs})
	if e := svc.LoadError(); e != "" {
		t.Fatalf("start: %s", e)
	}
	return svc, doc
}

func specJSON(t *testing.T, d *config.Document, id string) string {
	t.Helper()
	b, err := json.Marshal(d.Profiles[id])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantRefused(t *testing.T, what string, err error, ids ...string) {
	t.Helper()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("%s: %v, want a refusal", what, err)
	}
	all := strings.Join(ve.Messages, "\n")
	for _, id := range ids {
		if !strings.Contains(all, config.UnsupportedText(id, core.KindLlama)) {
			t.Errorf("%s: %q does not name %s", what, all, id)
		}
	}
	if len(ve.Messages) != len(ids) {
		t.Errorf("%s: %d messages, want one per profile: %q", what, len(ve.Messages), ve.Messages)
	}
}

// The scheduler starts on a configuration with 67 built-in profiles and
// uses the others; writes elsewhere, a restart and an import of its own
// export leave them as they were stored.
func TestUnsupportedProfilesAreKeptAsStored(t *testing.T) {
	ctx := context.Background()
	svc, stored := oldEnv(t, 67)
	same := func(what string, supported int) {
		t.Helper()
		if c := svc.Config(); !c.Configured || len(c.Profiles) != supported || len(c.Unsupported) != 67 {
			t.Fatalf("%s: %d profiles, %d unsupported", what, len(c.Profiles), len(c.Unsupported))
		}
		doc := svc.Document()
		for id := range stored.Profiles {
			if got, want := specJSON(t, doc, id), specJSON(t, stored, id); got != want {
				t.Fatalf("%s: %s is %s, was %s", what, id, got, want)
			}
		}
	}
	same("start", 2)
	if _, err := svc.PatchSettings(ctx, ui("x"), map[string]any{"ttl": "20m"}); err != nil {
		t.Fatal(err)
	}
	same("a setting", 2)
	svc = New(ctx, svc.o)
	same("a restart", 2)

	b, err := json.Marshal(svc.Document())
	if err != nil {
		t.Fatal(err)
	}
	doc, _, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	doc.Profiles["s2"] = scriptSpec()
	if _, err := svc.Import(ctx, ui("x"), doc, true); err != nil {
		t.Fatalf("import of its own export: %v", err)
	}
	same("its own export", 3)
	if v, _, err := svc.RevisionView(ctx, 1); err != nil || len(v.Profiles) != 69 {
		t.Fatalf("revision 1: %v", err)
	}
}

// Changed answer 1: a write makes no built-in profile and changes none; it
// may delete one.
func TestWritesOfUnsupportedProfilesAreRefused(t *testing.T) {
	ctx := context.Background()
	svc, _ := oldEnv(t, 5)
	rev := svc.Revision()

	_, err := svc.CreateProfile(ctx, ui("x"), "new", kept(t, `{"kind":"llama","model":"model-1.gguf"}`))
	wantRefused(t, "create", err, "new")
	_, err = svc.CreateProfile(ctx, ui("x"), "new", llama("model-1.gguf", 4096)) // no kind
	wantRefused(t, "create without kind", err, "new")
	edited := kept(t, strings.Replace(specJSON(t, svc.Document(), "old-03"), "{", `{"description":"edited",`, 1))
	_, err = svc.UpdateProfile(ctx, ui("x"), "old-03", edited)
	wantRefused(t, "update", err, "old-03")
	_, err = svc.UpdateProfile(ctx, ui("x"), "s", llama("model-1.gguf", 4096))
	wantRefused(t, "update of a script", err, "s")
	for _, stage := range []string{config.StageProduction, config.StageTest} {
		_, err = svc.SetStage(ctx, ui("x"), "old-03", stage)
		wantRefused(t, "stage "+stage, err, "old-03")
	}
	doc := svc.Document()
	doc.Profiles["new-a"], doc.Profiles["new-b"] = llama("model-1.gguf", 4096), llama("model-2.gguf", 4096)
	_, err = svc.Import(ctx, ui("x"), doc, true)
	wantRefused(t, "import", err, "new-a", "new-b")
	_, _, _, err = svc.CreateMissing(ctx, ui("x"), []NewProfile{{ID: "new", Spec: llama("model-1.gguf", 4096)}})
	wantRefused(t, "create missing", err, "new")
	_, err = svc.AddProfiles(ctx, ui("x"), map[string]*config.ProfileSpec{"new": llama("model-1.gguf", 4096)})
	wantRefused(t, "add", err, "new")
	if svc.Revision() != rev {
		t.Fatalf("a refused write made revision %d", svc.Revision())
	}

	if _, err := svc.DeleteProfile(ctx, ui("x"), "old-00"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if svc.Config().Unsupported["old-00"] != nil {
		t.Fatal("still there")
	}
}

// A rollback to before a profile became a script, and a restore of profiles
// taken out with their file, put the built-in ones back as stored; the
// warnings name each, since it cannot be used.
func TestRollbackAndRestoreOfUnsupportedProfilesWarn(t *testing.T) {
	ctx := context.Background()
	svc, _ := oldEnv(t, 5)
	before := svc.Revision()
	if _, err := svc.UpdateProfile(ctx, ui("x"), "old-03", scriptSpec()); err != nil {
		t.Fatalf("a built-in profile replaced by a script: %v", err)
	}
	// the profile of the file that is gone is unchanged: nothing looks for the file
	res, err := svc.Rollback(ctx, ui("x"), before)
	if err != nil {
		t.Fatal(err)
	}
	if want := config.UnsupportedText("old-03", core.KindLlama); len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("warnings %q, want only %q", res.Warnings, want)
	}
	if svc.Config().Profiles["old-03"] != nil || svc.Config().Unsupported["old-03"] == nil {
		t.Fatal("old-03 is not back as stored")
	}

	taken := ProfilesOfFile(svc.Document(), "model-1.gguf")
	if len(taken) != 1 {
		t.Fatalf("taken %v", taken)
	}
	if _, err := svc.RemoveProfiles(ctx, ui("x"), []string{"old-01"}); err != nil {
		t.Fatal(err)
	}
	res, err = svc.AddStoredProfiles(ctx, ui("x"), taken)
	if err != nil {
		t.Fatal(err)
	}
	if want := config.UnsupportedText("old-01", core.KindLlama); len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("warnings %q, want only %q", res.Warnings, want)
	}
}

// The stored text of a profile this version does not run is the same, byte
// for byte, through everything that writes the configuration: fields this
// version has no name for, their order and their spelling included.
func TestStoredTextOfAnUnsupportedProfileIsKeptByteForByte(t *testing.T) {
	ctx := context.Background()
	texts := map[string]string{
		"a": `{"ctx":4096,"model":"m.gguf","zz_from_elsewhere":{"b":[1,2.50],"a":null},"needs_mib":1000,"ttl":"10m","aliases":["old-a"],"extra_args":["--x","\u003cq\u003e"]}`,
		"b": `{"kind":"llama","engine":"llama","model":"sub/m.gguf","ctx":2048,"parallel":2,"kv_quant":"q8_0","flash_attn":false,"force_nodes":["n1"],"tensor_split":[1],"max_nodes":2,"host":"server","host_device_first":true,"ctx_above_trained":true,"load_stall_timeout":"3m0s","generated":true,"allow_tiers":[1]}`,
		"c": `{"kind":"of-a-later-version","model":5,"ttl":{"idle":"1h"},"script":["x"],"needs_mib":"many"}`,
	}
	dir := t.TempDir()
	st, err := bench.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs, err := cfgstore.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	doc := config.NewDocument()
	doc.Profiles["s"] = scriptSpec()
	for id, text := range texts {
		doc.Profiles[id] = kept(t, text)
	}
	if _, _, err := cs.Commit(ctx, cfgstore.Change{Doc: doc, Origin: ui("x").Origin}); err != nil {
		t.Fatal(err)
	}
	svc := New(ctx, Options{Store: cs})
	// in is what the newest revision's row holds, not what this version reads
	same := func(what string) {
		t.Helper()
		var row string
		if err := st.DB().QueryRow(`SELECT doc FROM config_revisions ORDER BY revision DESC LIMIT 1`).Scan(&row); err != nil {
			t.Fatal(err)
		}
		var d struct{ Profiles map[string]json.RawMessage }
		if err := json.Unmarshal([]byte(row), &d); err != nil {
			t.Fatal(err)
		}
		for id, text := range texts {
			if string(d.Profiles[id]) != text {
				t.Errorf("%s: %s is stored as\n%s, was\n%s", what, id, d.Profiles[id], text)
			}
		}
		if len(svc.Config().Unsupported) != len(texts) {
			t.Errorf("%s: unsupported %v", what, svc.Config().Unsupported)
		}
	}
	check := func(what string, res *Result, err error) {
		t.Helper()
		if err != nil || !res.Changed {
			t.Fatalf("%s: %+v, %v", what, res, err)
		}
		same(what)
	}
	if e := svc.LoadError(); e != "" {
		t.Fatal(e)
	}
	same("the first revision")
	first := svc.Revision()

	res, err := svc.PatchSettings(ctx, ui("x"), map[string]any{"ttl": "20m"})
	check("a setting, without force", res, err)
	res, err = svc.CreateProfile(ctx, ui("x"), "s2", scriptSpec())
	check("a new profile", res, err)
	svc = New(ctx, svc.o)
	res, err = svc.DeleteProfile(ctx, ui("x"), "s2")
	check("a delete after a restart", res, err)

	// an export that a client wrote again in another order, with a change
	b, _ := json.Marshal(svc.Document())
	var loose map[string]any
	if err := json.Unmarshal(b, &loose); err != nil {
		t.Fatal(err)
	}
	loose["profiles"].(map[string]any)["a"].(map[string]any)["ttl"] = "10m0s"
	loose["exclude_nodes"] = []string{"n9"}
	b, _ = json.MarshalIndent(loose, "", "  ")
	back, _, err := config.ParseDocument(b)
	if err != nil {
		t.Fatal(err)
	}
	res, err = svc.Import(ctx, ui("x"), back, true)
	check("an import of the export", res, err)

	res, err = svc.Rollback(ctx, ui("x"), first)
	check("a rollback", res, err)

	// the delete of the model file takes the profile that names it, as the
	// text says, and the trash record gives it back
	taken := ProfilesOfFile(svc.Document(), "m.gguf")
	if len(taken) != 1 || taken["a"] == nil {
		t.Fatalf("profiles of m.gguf: %v", taken)
	}
	if of := ProfilesOfFile(svc.Document(), "sub/m.gguf"); filepath.Separator == '/' && (len(of) != 1 || of["b"] == nil) {
		t.Fatalf("profiles of sub/m.gguf: %v", of)
	}
	record, _ := json.Marshal(taken)
	if _, err := svc.RemoveProfiles(ctx, ui("x"), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	back2 := map[string]*config.ProfileSpec{}
	if err := json.Unmarshal(record, &back2); err != nil {
		t.Fatal(err)
	}
	res, err = svc.AddStoredProfiles(ctx, ui("x"), back2)
	check("a restore of the file", res, err)
}
