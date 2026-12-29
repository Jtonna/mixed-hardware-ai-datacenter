package config

import (
	"strings"
	"sync"
	"testing"
)

// touches records every file a Build asks about.
type touches struct {
	mu    sync.Mutex
	paths []string
}

func (t *touches) exists(p string) bool {
	t.mu.Lock()
	t.paths = append(t.paths, p)
	t.mu.Unlock()
	return true
}
func (t *touches) trained(p string) (int, bool) {
	t.mu.Lock()
	t.paths = append(t.paths, p)
	t.mu.Unlock()
	return 2048, true
}

func storedDoc(model string, ctx int) *Document {
	return &Document{Profiles: map[string]*ProfileSpec{"p": {Model: model, Ctx: &ctx}}}
}

// A stored profile whose model path the path rule refuses is kept (it
// stays listed) and its file is never asked about: neither when it is kept
// as stored elsewhere (KeepPaths) nor as stored in the configuration
// (KeepModels), and its trained context is not read.
func TestStoredProfile_RefusedPathFileNotTouched(t *testing.T) {
	for _, model := range []string{"../outside.gguf", "/abs/outside.gguf", ".trash/0123/a.gguf", "sub//a.gguf"} {
		for name, o := range map[string]func(*touches) Options{
			"kept paths": func(tc *touches) Options {
				return Options{FileExists: tc.exists, TrainedCtx: tc.trained, KeepPaths: map[string]string{"p": model}}
			},
			"kept models": func(tc *touches) Options {
				return Options{FileExists: tc.exists, TrainedCtx: tc.trained, KeepModels: map[string]string{"p": model}}
			},
		} {
			tc := &touches{}
			cfg, err := Build(storedDoc(model, 8192), Bootstrap{ModelsDir: "/models"}, o(tc))
			if err != nil {
				t.Fatalf("%s %q: %v", name, model, err)
			}
			if cfg.Profiles["p"] == nil {
				t.Fatalf("%s %q: the profile is not listed", name, model)
			}
			if len(tc.paths) > 0 {
				t.Fatalf("%s %q: files asked about: %q", name, model, tc.paths)
			}
		}
	}
}

// A profile that keeps the rule is still checked as before.
func TestStoredProfile_GoodPathStillChecked(t *testing.T) {
	tc := &touches{}
	if _, err := Build(storedDoc("a.gguf", 1024), Bootstrap{ModelsDir: "/models"}, Options{FileExists: tc.exists, TrainedCtx: tc.trained, KeepPaths: map[string]string{"p": "a.gguf"}}); err != nil {
		t.Fatal(err)
	}
	if len(tc.paths) == 0 || !strings.HasPrefix(tc.paths[0], "/models/") {
		t.Fatalf("asked about %q", tc.paths)
	}
}
