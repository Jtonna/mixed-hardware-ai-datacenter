package script

import (
	"reflect"
	"testing"
)

// EngineMentions sees literal loads and engine() calls, with their lines,
// and not comments, data strings or other engines' names that share a
// prefix. An engine() call whose name is not a literal (a variable, a module
// constant, no name) is a Computed mention: which engine it names is not
// known without running the script, and the store's removal counts it.
func TestEngineMentions(t *testing.T) {
	src := `# old: load("@gamma//x.star", "y")
load("@gamma//split.star", "split")
load("@gammaray//other.star", "other")
ROLE = "gamma"
def plan(req, fleet):
    a = engine("gamma")
    b = engine(name = "gamma", build = "v1")
    c = engine("gamma", "v2")
    n = "gam" + "ma"
    d = engine(n)
    e = engine(ROLE)
    fail("gamma")
`
	got, err := EngineMentions(src)
	if err != nil {
		t.Fatal(err)
	}
	want := []EngineMention{
		{Engine: "gamma", Line: 2, Call: `load("@gamma//split.star")`},
		{Engine: "gammaray", Line: 3, Call: `load("@gammaray//other.star")`},
		{Engine: "gamma", Line: 6, Call: `engine("gamma")`},
		{Engine: "gamma", Line: 7, Call: `engine("gamma", build="v1")`},
		{Engine: "gamma", Line: 8, Call: `engine("gamma", build="v2")`},
		{Line: 10, Call: `engine(n)`, Computed: true},
		{Line: 11, Call: `engine(ROLE)`, Computed: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mentions\n got %+v\nwant %+v", got, want)
	}
	// computed in every form: keyword, no name, an expression, a call
	// over several lines
	got, err = EngineMentions("def f(x):\n    a = engine(name = x)\n    b = engine()\n    c = engine(\"ga\" + \"mma\", build = \"v1\")\n    d = engine(\n        x)\n")
	want = []EngineMention{
		{Line: 2, Call: `engine(name = x)`, Computed: true},
		{Line: 3, Call: `engine()`, Computed: true},
		{Line: 4, Call: `engine("ga" + "mma", build = "v1")`, Computed: true},
		{Line: 5, Call: `engine(...)`, Computed: true},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("computed\n got %+v %v\nwant %+v", got, err, want)
	}
	if _, err := EngineMentions("def x(:\n"); err == nil {
		t.Fatal("a script that does not parse gave no error")
	}
}

// A profile loads a library of another engine, and that library names an
// engine the store no longer has. Nothing in the profile's own text names
// it (the store's removal reads the library files too, api lastBuildUses);
// if it is missed anyway, the script gets the clean error "no engine" at
// run time, not a crash.
func TestALibraryNamingAGoneEngineFailsAtRunTime(t *testing.T) {
	h := newHost()
	other := h.engines["sdcpp/"]
	other.Lib = map[string][]byte{"helper.star": []byte("def pick():\n    return engine(\"gone\")\n")}
	h.engines["sdcpp/"], h.engines["sdcpp/master-1339"] = other, other
	src := `load("@sdcpp//helper.star", "pick")
def plan(req, fleet):
    e = pick()
    fail("unreachable")
`
	ms, err := EngineMentions(src)
	if err != nil || len(ms) != 1 || ms[0].Engine != "sdcpp" {
		t.Fatalf("mentions %+v %v", ms, err)
	}
	_, err = runScript(t, h, src)
	wantErr(t, err, KindInvalid, "no engine")
}

// Release review M1: the built-in used any other way than called by its
// name is a Computed mention (fail closed), each form on its own, and the
// identifiers named engine that are not the built-in are not.
func TestEngineMentions_TheBuiltInAsAValue(t *testing.T) {
	for name, src := range map[string]string{
		"an alias":               "E = engine\ndef plan(req, fleet):\n    e = E(\"aliased\")\n",
		"an argument":            "def mk(f):\n    return f(\"x\")\ndef plan(req, fleet):\n    e = mk(engine)\n",
		"a dict value":           "def plan(req, fleet):\n    e = {\"e\": engine}[\"e\"](\"x\")\n",
		"a list element":         "def plan(req, fleet):\n    e = [engine][0](\"x\")\n",
		"a default argument":     "def f(e = engine):\n    return e(\"x\")\n",
		"a lambda":               "g = lambda: engine\n",
		"a rebinding in a def":   "def f():\n    e = engine\n    return e(\"x\")\n",
		"in parentheses":         "def plan(req, fleet):\n    e = (engine)(\"x\")\n",
		"a struct field":         "def plan(req, fleet):\n    s = struct(f = engine)\n",
		"a def named engine":     "def engine(n):\n    return n\n",
		"a load bound to engine": "load(\"@lib//f.star\", engine = \"pick\")\n",
		"a library's engine":     "load(\"@lib//f.star\", e = \"engine\")\n",
		"a parameter":            "def f(engine):\n    return engine(\"x\")\n",
		"a loop variable":        "def f(xs):\n    for engine in xs:\n        pass\n",
	} {
		ms, err := EngineMentions(src)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		computed := false
		for _, m := range ms {
			computed = computed || m.Computed
		}
		if !computed {
			t.Errorf("%s: no computed mention in %+v", name, ms)
		}
	}
	ms, err := EngineMentions("# engine = x\ndef plan(req, fleet):\n    a = engine(\"gamma\")\n    b = f(engine = 1)\n    c = req.engine\n    d = \"engine\"\n")
	want := []EngineMention{{Engine: "gamma", Line: 3, Call: `engine("gamma")`}}
	if err != nil || !reflect.DeepEqual(ms, want) {
		t.Fatalf("not the built-in as a value: %+v %v, want %+v", ms, err, want)
	}
	// the line is what a person reads in the refusal
	ms, _ = EngineMentions("E = engine\n")
	if len(ms) != 1 || ms[0].Line != 1 || ms[0].Call != "E = engine" {
		t.Fatalf("an alias: %+v", ms)
	}
}
