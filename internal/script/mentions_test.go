package script

import (
	"reflect"
	"testing"
)

// EngineMentions sees literal loads and engine() calls, with their lines,
// and not comments, data strings, other engines' names that share a prefix,
// or computed names.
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
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mentions\n got %+v\nwant %+v", got, want)
	}
	if _, err := EngineMentions("def x(:\n"); err == nil {
		t.Fatal("a script that does not parse gave no error")
	}
}

// The miss EngineMentions documents: a profile loads a library of another
// engine, and that library names an engine the store no longer has. Nothing
// in the profile's own text names it; at run time the script gets the clean
// error "no engine", not a crash.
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
