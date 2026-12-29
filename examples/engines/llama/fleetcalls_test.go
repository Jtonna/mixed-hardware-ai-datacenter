package llama_test

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// The library calls fleet.place and fleet.wait only inside fleet_place and
// fleet_wait, which test for them first: an older scheduler, which has
// neither, still runs a profile built on the library.
func TestLibraryCallsFleetPlaceAndWaitOnlyGuarded(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("lib", "*.star"))
	if err != nil || len(files) == 0 {
		t.Fatalf("library files: %v %v", files, err)
	}
	// a call, an alias (p = fleet.place) or getattr(fleet, "place")
	call := regexp.MustCompile(`\bfleet\s*\.\s*(place|wait)\b|\bgetattr\s*\(\s*fleet\s*,\s*["'](place|wait)["']`)
	def := regexp.MustCompile(`^def\s+(\w+)`)
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		fn, inDoc := "", false
		for i, line := range strings.Split(string(src), "\n") {
			if m := def.FindStringSubmatch(line); m != nil {
				fn = m[1]
			} else if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
				fn = "" // top level
			}
			code := line
			if n := strings.Count(code, `"""`); n > 0 {
				if n%2 == 1 {
					inDoc = !inDoc
				}
				continue // a docstring line
			}
			if inDoc {
				continue
			}
			if j := strings.Index(code, "#"); j >= 0 {
				code = code[:j]
			}
			if m := call.FindStringSubmatch(code); m != nil {
				name := m[1] + m[2]
				if fn != "fleet_"+name || m[2] != "" {
					t.Errorf("%s:%d: fleet.%s used outside fleet_%s (in %q): call fleet_%s(fleet, ...) instead", f, i+1, name, name, fn, name)
				}
			}
		}
	}
}

// fleet_place and fleet_wait on a scheduler with fleet.place and fleet.wait
// and on one without them.
func TestFleetPlaceAndWaitHelpers(t *testing.T) {
	g, th := loadLib(t)
	errWaited := errors.New("waited")
	var placed starlark.Tuple
	var placedKw []starlark.Tuple
	newer := starlarkstruct.FromStringDict(starlark.String("fleet"), starlark.StringDict{
		"place": starlark.NewBuiltin("fleet.place", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kw []starlark.Tuple) (starlark.Value, error) {
			placed, placedKw = args, kw
			return starlark.String("answer"), nil
		}),
		"wait": starlark.NewBuiltin("fleet.wait", func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, _ []starlark.Tuple) (starlark.Value, error) {
			return nil, errWaited
		}),
	})
	older := starlarkstruct.FromStringDict(starlark.String("fleet"), starlark.StringDict{})

	got, err := starlark.Call(th, g["fleet_place"], starlark.Tuple{newer, starlark.MakeInt(9000)},
		[]starlark.Tuple{{starlark.String("evict"), starlark.False}})
	if err != nil || got != starlark.String("answer") || len(placed) != 1 || len(placedKw) != 1 || placedKw[0][0] != starlark.String("evict") {
		t.Fatalf("fleet_place with fleet.place: %v %v, args %v %v", got, err, placed, placedKw)
	}
	if got, err := starlark.Call(th, g["fleet_place"], starlark.Tuple{older, starlark.MakeInt(9000)}, nil); err != nil || got != starlark.None {
		t.Fatalf("fleet_place without fleet.place: %v %v, want None", got, err)
	}
	if _, err := starlark.Call(th, g["fleet_wait"], starlark.Tuple{newer, starlark.String("no room yet")}, nil); !errors.Is(err, errWaited) {
		t.Fatalf("fleet_wait with fleet.wait: %v, want fleet.wait's", err)
	}
	if _, err := starlark.Call(th, g["fleet_wait"], starlark.Tuple{older, starlark.String("no room yet")}, nil); err == nil || !strings.Contains(err.Error(), "no room yet") {
		t.Fatalf("fleet_wait without fleet.wait: %v, want a failure naming the message", err)
	}
}
