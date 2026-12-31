package cfgsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// released runs the rest of a test as the shipped program does: without the
// built-in profiles.
func released(t *testing.T) {
	t.Helper()
	was := config.BuiltinForTests(false)
	t.Cleanup(func() { config.BuiltinForTests(was) })
}

func scriptSpec() *config.ProfileSpec {
	return &config.ProfileSpec{Kind: "script", Script: "def plan(req, fleet):\n    return None\n"}
}

// oldEnv is a database an older version wrote, opened by this one: n
// built-in profiles (one of a file that is gone, one with an alias, one
// that writes its kind), a script and a command profile.
func oldEnv(t *testing.T, n int) (svc *Service, stored *config.Document) {
	t.Helper()
	ctx := context.Background()
	old, _ := storedEnv(t)
	doc := config.NewDocument()
	for i := range n {
		doc.Profiles[fmt.Sprintf("old-%02d", i)] = llama(fmt.Sprintf("model-%d.gguf", i%7), 4096+i)
	}
	doc.Profiles["old-00"].Model = "gone.gguf"
	doc.Profiles["old-01"].Aliases = []string{"old-name"}
	doc.Profiles["old-02"].Kind = "llama"
	doc.Profiles["s"] = scriptSpec()
	doc.Profiles["c"] = &config.ProfileSpec{Kind: "command", Cmd: "serve ${PORT}", NeedsMiB: 100}
	if _, err := old.Import(ctx, ui("x"), doc, true); err != nil {
		t.Fatal(err)
	}
	released(t)
	o := old.o
	o.Parse.FileExists = func(p string) bool { return !strings.HasSuffix(p, "gone.gguf") }
	svc = New(ctx, o)
	if e := svc.LoadError(); e != "" {
		t.Fatalf("start: %s", e)
	}
	return svc, old.Document()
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
	doc, err := config.ParseDocument(b)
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

	_, err := svc.CreateProfile(ctx, ui("x"), "new", &config.ProfileSpec{Kind: "llama", Model: "model-1.gguf"})
	wantRefused(t, "create", err, "new")
	_, err = svc.CreateProfile(ctx, ui("x"), "new", llama("model-1.gguf", 4096)) // no kind
	wantRefused(t, "create without kind", err, "new")
	p := *svc.Document().Profiles["old-03"]
	p.Description = "edited"
	_, err = svc.UpdateProfile(ctx, ui("x"), "old-03", &p)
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
	res, err = svc.AddStoredProfiles(ctx, ui("x"), taken, "restored profiles")
	if err != nil {
		t.Fatal(err)
	}
	if want := config.UnsupportedText("old-01", core.KindLlama); len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("warnings %q, want only %q", res.Warnings, want)
	}
}
