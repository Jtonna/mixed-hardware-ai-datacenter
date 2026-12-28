package script

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A profile's engines pin (Request.Engines) decides both the build a
// load("@<engine>//...") reads and the build engine(<engine>) returns.

// pinHost has two builds of engine "toy" whose libraries differ; active
// names the active one.
func pinHost(active string) *fakeHost {
	mk := func(build string) Engine {
		return Engine{Name: "toy", Build: build, Runtime: "program",
			Platforms: map[string][]string{"linux-x86_64-cuda": {"serve"}},
			Lib:       map[string][]byte{"which.star": []byte("WHICH = \"" + build + "\"\n")}}
	}
	h := newHost()
	h.engines["toy/a"], h.engines["toy/b"] = mk("a"), mk("b")
	h.engines["toy/"] = mk(active)
	return h
}

// pinScript loads the library and runs engine("toy"<build>).
func pinScript(build string) string {
	return `load("@toy//which.star", "WHICH")

def plan(req, fleet):
    e = engine("toy"` + build + `)
    return plan([role("n1", e, program = "serve", args = ["--lib", WHICH])], api = "chat")
`
}

func runPinned(t *testing.T, h *fakeHost, src string, pins map[string]string) (Plan, error) {
	t.Helper()
	return Run(context.Background(), src, Request{Profile: "p", Model: "p", Engines: pins}, h, Limits{})
}

// libAndBuild is what the plan's one role got: the library's WHICH and the
// programs' build.
func libAndBuild(t *testing.T, p Plan) (lib, build string) {
	t.Helper()
	if len(p.Roles) != 1 || len(p.Roles[0].Args) != 2 {
		t.Fatalf("roles %+v", p.Roles)
	}
	return p.Roles[0].Args[1], p.Roles[0].Build
}

func TestPin_LibraryAndProgramsFromThePinnedBuild(t *testing.T) {
	for _, c := range []struct {
		name   string
		active string
		pins   map[string]string
		want   string
	}{
		{"no pin follows the active build", "a", nil, "a"},
		{"no pin follows the active build after a switch", "b", nil, "b"},
		{"an empty pin map is no pin", "b", map[string]string{}, "b"},
		{"a pin wins over the active build", "a", map[string]string{"toy": "b"}, "b"},
		{"a switch of the active build does not move the pin", "b", map[string]string{"toy": "a"}, "a"},
		{"a pin of another engine changes nothing here", "a", map[string]string{"sdcpp": "master-1339"}, "a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := runPinned(t, pinHost(c.active), pinScript(""), c.pins)
			if err != nil {
				t.Fatal(err)
			}
			if lib, build := libAndBuild(t, p); lib != c.want || build != c.want {
				t.Fatalf("library of build %s, programs of build %s; want both %s", lib, build, c.want)
			}
		})
	}
}

// engine(name, build=<the pin>) is allowed; another build is refused, so
// a profile never runs programs of one build with the library of another.
func TestPin_ExplicitBuild(t *testing.T) {
	pins := map[string]string{"toy": "b"}
	p, err := runPinned(t, pinHost("a"), pinScript(`, build = "b"`), pins)
	if err != nil {
		t.Fatal(err)
	}
	if lib, build := libAndBuild(t, p); lib != "b" || build != "b" {
		t.Fatalf("library %s, programs %s", lib, build)
	}
	_, err = runPinned(t, pinHost("a"), pinScript(`, build = "a"`), pins)
	want := `engine: build "a" of engine "toy" is not the build the profile pins (engines: toy: b)`
	if se, ok := err.(*Error); !ok || se.Kind != KindInvalid || !strings.Contains(se.Msg, want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	// without a pin, an explicit build works as before
	if p, err := runPinned(t, pinHost("b"), pinScript(`, build = "a"`), nil); err != nil {
		t.Fatal(err)
	} else if lib, build := libAndBuild(t, p); lib != "b" || build != "a" {
		t.Fatalf("unpinned: library %s (the active build's), programs %s", lib, build)
	}
}

// A pinned build that is not in the store fails the run with the build's
// name, at the load and (for a script without one) at engine().
func TestPin_MissingBuild(t *testing.T) {
	pins := map[string]string{"toy": "c"}
	_, err := runPinned(t, pinHost("a"), pinScript(""), pins)
	if err == nil || !strings.Contains(err.Error(), `no build "c" of engine "toy" (the build the profile's engines pin names)`) {
		t.Fatalf("load: %v", err)
	}
	noLoad := `def plan(req, fleet):
    e = engine("toy")
    return plan([role("n1", e, program = "serve")], api = "chat")
`
	_, err = runPinned(t, pinHost("a"), noLoad, pins)
	if err == nil || !strings.Contains(err.Error(), `engine: no build "c" of engine "toy" (the build the profile's engines pin names)`) {
		t.Fatalf("engine(): %v", err)
	}
}

// The pin does not leak between runs: the same host and script, run
// pinned and then unpinned, give each its own build.
func TestPin_PerRun(t *testing.T) {
	h := pinHost("a")
	var got []string
	for _, pins := range []map[string]string{{"toy": "b"}, nil, {"toy": "b"}} {
		p, err := runPinned(t, h, pinScript(""), pins)
		if err != nil {
			t.Fatal(err)
		}
		lib, _ := libAndBuild(t, p)
		got = append(got, lib)
	}
	if !slices.Equal(got, []string{"b", "a", "b"}) {
		t.Fatalf("libraries per run %v", got)
	}
}

// No pin is today's behaviour: an images-shaped profile (one sd-server
// role on the active build, library from the active build) plans exactly
// the same with no pin, an empty pin map, a pin of another engine, and a
// pin naming the build that is active anyway.
func TestPin_UnpinnedImagesProfileUnchanged(t *testing.T) {
	h := newHost()
	sd := h.engines["sdcpp/"]
	sd.Lib = map[string][]byte{"sd.star": []byte("STEPS = \"20\"\n")}
	h.engines["sdcpp/"], h.engines["sdcpp/master-1339"] = sd, sd
	src := `load("@sdcpp//sd.star", "STEPS")

def plan(req, fleet):
    e = engine("sdcpp")
    n = fleet.nodes(can_run = e, fits = mem(device_mib = 6500))[0]
    return plan([role(n, e, program = "sd-server", args = ["--steps", STEPS, "--port", PORT],
        needs = mem(device_mib = 6500), serves = True)], api = "images", keep = "always")
`
	base, err := runPinned(t, h, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(base.Roles) != 1 || base.Roles[0].Build != "master-1339" || base.API != "images" || base.Roles[0].Args[1] != "20" {
		t.Fatalf("base plan %+v", base)
	}
	want, _ := json.Marshal(base)
	for _, pins := range []map[string]string{{}, {"llama": "b099"}, {"sdcpp": "master-1339"}} {
		p, err := runPinned(t, h, src, pins)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(p); string(got) != string(want) {
			t.Fatalf("pins %v:\n got %s\nwant %s", pins, got, want)
		}
	}
}
