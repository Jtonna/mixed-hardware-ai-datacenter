package llama_test

import (
	"strings"
	"testing"

	"go.starlark.net/starlark"
)

// server_args names the model file through MODELS, which the local
// launcher fills with the scheduler's own models folder: a script cannot
// read that folder, so whatever cl says of models_dir (nothing, or another
// folder) must not reach the argv.
func TestServerArgsNeedNoModelsDir(t *testing.T) {
	g, th := loadLib(t)
	cases, _ := profileCases(t)
	c := cases[0]
	pl := placements()[0].Placement
	for _, dir := range []string{"", "/somewhere/else", c.cfg.ModelsDir} {
		cl := clDict(c.cfg).with("models_dir", dir)
		v, err := starlark.Call(th, g["server_args"], starlark.Tuple{toStar(profDict(c.p)), toStar(plDict(pl)), toStar(cl)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := v.(starlark.Tuple)
		if e := string(r[2].(starlark.String)); e != "" {
			t.Fatalf("models_dir %q: %s", dir, e)
		}
		args := fromStar(r[0]).([]any)
		var model string
		for i, a := range args {
			if a == "-m" || a == "--model" {
				model = args[i+1].(string)
			}
		}
		if want := "{models}/" + c.p.Model; model != want {
			t.Fatalf("models_dir %q: model argument %q, want %q", dir, model, want)
		}
		if strings.Contains(strings.Join(func() []string {
			s := []string{}
			for _, a := range args {
				s = append(s, a.(string))
			}
			return s
		}(), " "), "/somewhere/else") {
			t.Fatal("cl's models_dir reached the argv")
		}
	}
}
