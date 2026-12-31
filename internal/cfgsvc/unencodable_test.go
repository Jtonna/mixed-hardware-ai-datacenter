package cfgsvc

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
)

// A configuration that cannot be written as JSON is refused; it is never
// stored as an empty one.
func TestADocumentThatCannotBeStoredIsRefused(t *testing.T) {
	ctx := context.Background()
	withNaN := func(d *config.Document) {
		p := scriptSpec()
		p.Options = map[string]any{"x": math.NaN()}
		d.Profiles["s"] = p
	}
	for name, write := range map[string]func(e *env) error{
		"a change": func(e *env) error {
			_, err := e.svc.mutate(ctx, ui("a"), mutation{fn: func(d *config.Document) error { withNaN(d); return nil }})
			return err
		},
		"an import": func(e *env) error {
			d := e.svc.Document()
			withNaN(d)
			_, err := e.svc.Import(ctx, ui("a"), d, true)
			return err
		},
		"a new profile": func(e *env) error {
			p := scriptSpec()
			p.Options = map[string]any{"x": math.Inf(1)}
			_, err := e.svc.CreateProfile(ctx, ui("a"), "s", p)
			return err
		},
	} {
		e := newEnv(t)
		if _, err := e.svc.CreateProfile(ctx, ui("a"), "m", cmdSpec(100)); err != nil {
			t.Fatal(err)
		}
		rev := e.svc.Revision()
		err := write(e)
		var ve *ValidationError
		if !errors.As(err, &ve) || !strings.Contains(err.Error(), "cannot be stored") {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
		r, gerr := e.cs.Latest(ctx)
		if gerr != nil || r == nil {
			t.Fatalf("%s: %v", name, gerr)
		}
		if e.svc.Revision() != rev || r.Revision != rev || r.Doc.Profiles["m"] == nil || e.svc.Document().Profiles["m"] == nil {
			t.Errorf("%s: revision %d (stored %d), want %d with the profile m", name, e.svc.Revision(), r.Revision, rev)
		}
	}
}
