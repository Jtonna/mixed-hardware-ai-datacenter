package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The real figures of a load whose log disagreed with the projection: 5194
// MiB logged on a card, 5029 projected (its parts rounded up; 5027 as
// llama.cpp sums them), and after it a need of 6603 MiB against 6436.
const learnedText5194 = "alpha--script: the load log disagrees with the memory llama.cpp projected (node-1 logged 5194 MiB, projected 5029 (+165, tolerance 50)); loads are planned with the logged figures until the llama build changes"

// learning is a family whose alpha learns at its first load: from then on
// its twin's plan needs `after` MiB, and the load warns with text.
func learning(t *testing.T, text string, after int, edit func(e map[string]any)) (*fakeAPI, string) {
	t.Helper()
	f, url := family(t)
	need := func(plan map[string]any, mib int) {
		if rows := list(obj(plan["memory"])["nodes"]); len(rows) > 0 {
			obj(rows[0])["will_take_mib"] = mib
		} else {
			obj(list(obj(plan["script"])["roles"])[0])["device_mib"] = mib
		}
	}
	need(f.plans["alpha"], 6436)
	need(f.plans["alpha--script"], 6436)
	opts := obj(f.profiles["alpha--script"]["options"])
	opts["device_mib"], opts["buffers_mib"], opts["buffers_device_mib"] = 6436, 5029, 5027
	row := obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])
	row["projected_model_mib"], row["projected_context_mib"], row["projected_compute_mib"], row["projected_output_mib"], row["projected_self_mib"] = 4500, 400, 129, 0, 5027
	f.onLoad = func() {
		need(f.plans["alpha--script"], after)
		if text == "" {
			return
		}
		w := strings.TrimPrefix(text, "alpha--script: ")
		e := map[string]any{"ts": f.events[len(f.events)-1]["ts"], "type": "learnedNeed", "severity": "warn", "profile": "alpha--script",
			"nodes": []string{"node-1"}, "summary": text, "data": map[string]any{"measure": "llama/x/c65536/0|node-1|llama@files:d1c", "warning": w}}
		if edit != nil {
			edit(e)
		}
		f.events = append(f.events, e)
	}
	return f, url
}

// A load that teaches its twin more than was projected passes its test with
// a note, and swap and plan then accept exactly that much more, no other
// amount.
func TestALearnedNeedIsANote(t *testing.T) {
	quickHistory(t)
	f, url := learning(t, learnedText5194, 6603, nil)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, v, errs := runModelTest(t, url, file, "alpha")
	l := obj(v["learned"])
	got := fmt.Sprint(l["node"], l["logged_mib"], l["projected_mib"], l["replaced_mib"], l["delta_mib"])
	if code != 0 || v["pass"] != true || got != fmt.Sprint("node-1", 5194, 5029, 5027, 167) || str(l["event"]) != learnedText5194 || !strings.Contains(errs, "the need rises by 167") {
		t.Fatalf("test: exit %d, learned %s: %s\n%v", code, got, errs, v)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), `"delta_mib":167`) {
		t.Errorf("the line does not hold it: %s", b)
	}
	// the need the library makes of the logged figure
	f.peaks = map[string]string{"node-1": fmt.Sprintf(`{"node": "node-1", "reduced_by": "alpha--script", "reduced": {"v": %s, "self_check": {"marked": true, "in_force_mib": {"node-1": 5194}}}}`, reducedVersion(t))}
	pl, err := runTwin(t, f.profiles["alpha--script"], f, "b1")
	if err != nil || pl.Roles[0].Needs.DeviceMiB != 6603 {
		t.Fatalf("the script's own need: %v %+v", err, pl.Roles)
	}
	// plan alone knows no test and names the difference; with the file it accepts it
	if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha"); code != 1 || strings.Contains(errs, "learned need accepted") {
		t.Errorf("plan without the file: exit %d: %s", code, errs)
	}
	const says = "learned need accepted: the twin needs 6603 MiB on node-1, Go 6436, 167 more"
	if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha", "--model-test", file); code != 0 || !strings.Contains(errs, says) {
		t.Errorf("plan with the file: exit %d: %s", code, errs)
	}
	for _, after := range []int{6601, 6602, 6604, 6435, 6269} {
		obj(list(obj(f.plans["alpha--script"]["script"])["roles"])[0])["device_mib"] = after
		if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--model-test", file); code != 1 || !strings.Contains(errs, "need on node-1") {
			t.Errorf("swap at %d MiB: exit %d: %s", after, code, errs)
		}
	}
	obj(list(obj(f.plans["alpha--script"]["script"])["roles"])[0])["device_mib"] = 6603
	// as much more of another need is not it
	role := obj(list(obj(f.plans["alpha--script"]["script"])["roles"])[0])
	role["device_mib"], role["ram_mib"] = 6436, 167
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--model-test", file); code != 1 || !strings.Contains(errs, "host RAM") {
		t.Errorf("swap with 167 MiB more RAM: exit %d: %s", code, errs)
	}
	role["device_mib"], role["ram_mib"] = 6603, 0
	// a second test, whose load teaches nothing new, still finds the first
	f.onLoad = nil
	if code, v, errs := runModelTest(t, url, file, "alpha"); code != 0 || v["learned"] != nil {
		t.Fatalf("second test: exit %d: %s", code, errs)
	}
	code, out, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--model-test", file, "--apply")
	if code != 0 || !strings.Contains(errs, "alpha: "+says) || !strings.Contains(out, `"learned": "`+says) || kindOf(f.profiles["alpha"]) != "script" {
		t.Fatalf("swap: exit %d: %s\n%s", code, errs, out)
	}
}

// reducedVersion is the library's REDUCED_VERSION.
func reducedVersion(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../lib/llama.star")
	if err != nil {
		t.Fatal(err)
	}
	_, v, ok := strings.Cut(string(b), "\nREDUCED_VERSION = ")
	if !ok {
		t.Fatal("no REDUCED_VERSION")
	}
	v, _, _ = strings.Cut(v, "\n")
	return v
}

// A learned need does not carry a twin whose own newest test failed, though
// a sibling's test of the same model file passed after it.
func TestALearnedNeedWantsItsOwnPassedTest(t *testing.T) {
	quickHistory(t)
	f, url := learning(t, learnedText5194, 6603, nil)
	good := f.answers["alpha--script"]
	f.answers["alpha--script"] = func(int) string { return "I like long walks and good weather." }
	f.answers["beta--script"] = good
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, v, errs := runModelTest(t, url, file, "alpha")
	if code != 1 || v["learned"] == nil {
		t.Fatalf("alpha's failed test: exit %d: %s %v", code, errs, v)
	}
	f.onLoad = nil
	if code, _, errs := runModelTest(t, url, file, "beta"); code != 0 {
		t.Fatalf("beta's test: %s", errs)
	}
	swap := func(names string) (int, string) {
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", names, "--model-test", file)
		return code, errs
	}
	if code, errs := swap("alpha"); code != 1 || !strings.Contains(errs, "its own newest model test did not pass") {
		t.Errorf("swap on beta's test: exit %d: %s", code, errs)
	}
	if code, errs := swap("beta"); code != 0 {
		t.Errorf("beta, which learned nothing: %s", errs)
	}
	// test itself is not held back, and its pass is what the swap wants
	f.answers["alpha--script"] = good
	if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
		t.Fatalf("alpha's second test: %s", errs)
	}
	if code, errs := swap("alpha"); code != 0 {
		t.Errorf("swap on its own test: %s", errs)
	}
}

// Everything else about a learned need still fails the test.
func TestOtherLearnedNeedsFail(t *testing.T) {
	data := func(k string, v any) func(e map[string]any) { return func(e map[string]any) { obj(e["data"])[k] = v } }
	lower := strings.NewReplacer("5194", "4800", "+165", "-229").Replace(learnedText5194)
	for name, c := range map[string]struct {
		text string
		edit func(e map[string]any)
	}{
		"a lower figure":                        {lower, nil},
		"a lower figure above the replaced one": {strings.NewReplacer("5194", "5028", "+165", "-1").Replace(learnedText5194), nil},
		"figures that do not add up":            {strings.Replace(learnedText5194, "+165", "+166", 1), nil},
		"another node":                          {strings.Replace(learnedText5194, "node-1", "node-2", 1), nil},
		"another node's row":                    {learnedText5194, data("measure", "llama/x/c65536/0|node-2|llama@files:d1c")},
		"another profile's words":               {strings.Replace(learnedText5194, "alpha--script", "beta--script", 1), nil},
		"another warning":                       {"alpha--script: the log names a checkpoint of 200 MiB, 100 expected", nil},
		"a warning beside it":                   {learnedText5194 + "; and more", nil},
		"another event with its text":           {learnedText5194, func(e map[string]any) { e["type"] = "loadWarning" }},
		"an error":                              {learnedText5194, func(e map[string]any) { e["severity"] = "error" }},
		"after the unload":                      {learnedText5194, func(e map[string]any) { e["ts"] = e["ts"].(int64) + 3600_000 }},
	} {
		t.Run(name, func(t *testing.T) {
			quickHistory(t)
			_, url := learning(t, c.text, 6603, c.edit)
			file := filepath.Join(t.TempDir(), "tests.jsonl")
			if code, v, errs := runModelTest(t, url, file, "alpha"); code != 1 || v["pass"] != false || v["learned"] != nil {
				t.Fatalf("exit %d: %s %v", code, errs, v)
			}
		})
	}
}

// A learned need only goes up. A logged figure above the projected one but
// below the one it replaces would let the twin need less than Go: neither a
// new test nor an older line teaches it.
func TestALearnedNeedOnlyGoesUp(t *testing.T) {
	quickHistory(t)
	f, url := learning(t, learnedText5194, 6430, nil)
	obj(f.profiles["alpha--script"]["options"])["buffers_device_mib"] = 5200 // logged 5194, projected 5029
	obj(list(obj(f.plans["alpha"]["memory"])["nodes"])[0])["projected_self_mib"] = 5200
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, v, errs := runModelTest(t, url, file, "alpha")
	if code != 1 || v["pass"] != false || v["learned"] != nil || !strings.Contains(errs, "learnedNeed") {
		t.Fatalf("test: exit %d: %s %v", code, errs, v)
	}
	// the failed line holds the event's words, and the twin plans 6 MiB less now
	if code, _, errs := tool(t, "plan", "--api", url, "--profiles", "alpha", "--model-test", file); code != 1 || strings.Contains(errs, "learned need accepted") {
		t.Errorf("plan at 6430 of 6436 MiB: exit %d: %s", code, errs)
	}
}

// Only a single.star twin learns. A one-node group twin does not, though the
// event, the node, the programs and the figures all fit; nor does split.star.
func TestOnlySingleStarLearns(t *testing.T) {
	f, url := zoneFleet(t)
	f.auto("beta", []int{1}, "zone-1")
	makeGroup(t, url, "beta")
	made := obj(f.profiles["beta--script"]["options"])
	if fmt.Sprint(made["workers"]) != "0" || made["host_from_group"] != true {
		t.Fatalf("not a one-node group twin: %v", made)
	}
	text := strings.NewReplacer("alpha", "beta", "node-1", "zone-1").Replace(learnedText5194)
	event := historyEvent{Type: "learnedNeed", Severity: "warn", Summary: text, Data: map[string]any{"measure": "llama/x/c32768/0|zone-1|llama@files:d1v"}}
	line := ModelTest{Twin: "beta--script", Platform: vulkanPlatform, Programs: map[string]string{vulkanPlatform: "d1v"}}
	newLine, oldLine := line, line
	newLine.Learned = &Learned{Node: "zone-1", LoggedMiB: 5194, ProjectedMiB: 5029, ReplacedMiB: 5027, DeltaMiB: 167}
	oldLine.Why = []string{"warn event learnedNeed: " + text}
	for _, c := range []struct {
		script string
		drop   []string // the options that make it another script's
		learns bool
	}{
		{"group-split.star", nil, false},
		{"split.star", []string{"group_platform"}, false},
		{"single.star", []string{"group_platform", "weight_1"}, true},
	} {
		opts := maps.Clone(made)
		opts["buffers_device_mib"] = int64(5027)
		for _, k := range c.drop {
			delete(opts, k)
		}
		if got := scriptName(opts); got != c.script {
			t.Fatalf("the options are %s's, want %s", got, c.script)
		}
		body := map[string]any{"options": opts}
		for from, l := range map[string]*Learned{
			"its test's event": learnedFrom(event, "beta--script", "zone-1", body),
			"a line":           learnedOf([]ModelTest{newLine}, "beta--script", body),
			"an older line":    learnedOf([]ModelTest{oldLine}, "beta--script", body),
		} {
			if (l != nil) != c.learns {
				t.Errorf("%s from %s: learned %v, want learned %v", c.script, from, l, c.learns)
			}
		}
	}
}

// A twin that learned in a test an older tool failed never warns again, and
// its plan stays higher: the failed line's reason is read, so the next test
// runs. On other programs, or with other figures, it does not count.
func TestAnOlderFailedLineTeachesToo(t *testing.T) {
	quickHistory(t)
	f, url := learning(t, "", 6603, nil)
	f.onLoad()
	f.onLoad = nil
	old := ModelTest{Format: modelTestFormat, Twin: "alpha--script", Model: ModelFile{"example.gguf", 4096, 1700000000000}, Build: "b0", Platform: "linux-x86_64-cuda",
		Programs: map[string]string{"linux-x86_64-cuda": "d1c"}, Why: []string{"warn event learnedNeed: " + learnedText5194}}
	try := func(edit func(m *ModelTest)) (int, string) {
		m := old
		m.Programs = maps.Clone(old.Programs)
		if edit != nil {
			edit(&m)
		}
		file := filepath.Join(t.TempDir(), "tests.jsonl")
		if err := appendRecord(file, &m); err != nil {
			t.Fatal(err)
		}
		code, _, errs := runModelTest(t, url, file, "alpha")
		return code, errs
	}
	for name, edit := range map[string]func(m *ModelTest){
		"other programs": func(m *ModelTest) { m.Programs["linux-x86_64-cuda"] = "d0" },
		"no programs":    func(m *ModelTest) { m.Programs = nil },
		"another twin":   func(m *ModelTest) { m.Twin = "beta--script" },
		"other figures": func(m *ModelTest) {
			m.Learned = &Learned{Node: "node-1", LoggedMiB: 5194, ProjectedMiB: 5029, ReplacedMiB: 5000, DeltaMiB: 167}
		},
	} {
		if code, errs := try(edit); code != 1 || !strings.Contains(errs, "need on node-1") || f.loads != 0 {
			t.Errorf("%s: exit %d: %s", name, code, errs)
		}
	}
	if code, errs := try(nil); code != 0 || f.loads != 1 {
		t.Errorf("the retest: exit %d: %s", code, errs)
	}
}

// The static check of test and swap keeps a group twin's own split when Go
// would split otherwise now, and still wants equal needs. A refresh writes
// Go's split now together with its needs.
func TestAnotherSplitOfGoSinceMake(t *testing.T) {
	quickHistory(t)
	f, url := zoneFleet(t)
	f.automatic("beta", []int{8, 18, 16}, "gpu-1", "zone-1", "zone-2")
	makeGroup(t, url, "beta", "--n-layer", "beta=41")
	f.loadOn = []string{"gpu-1", "zone-1", "zone-2"}
	argv := obj(f.runs[len(f.runs)-1])["argv"].([]any)
	argv[5] = "17,17,8"
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	if code, _, errs := runModelTest(t, url, file, "beta"); code != 0 {
		t.Fatalf("test: %s", errs)
	}
	swap := func() (int, string) {
		code, _, errs := tool(t, "swap", "--api", url, "--profiles", "beta", "--model-test", file)
		return code, errs
	}
	if code, errs := swap(); code != 0 {
		t.Fatalf("swap: %s", errs)
	}
	row := obj(list(obj(f.plans["beta"]["memory"])["nodes"])[1])
	row["will_take_mib"] = 6950
	if code, errs := swap(); code != 1 || !strings.Contains(errs, "make --refresh") {
		t.Fatalf("swap with another need: exit %d: %s", code, errs)
	}
	if code, _, errs := tool(t, "make", "--refresh", "--api", url, "--profiles", "beta", "--build", "b1", "--apply"); code != 0 {
		t.Fatalf("refresh: %s", errs)
	}
	o := obj(f.profiles["beta--script"]["options"])
	if got := fmt.Sprintf("%v %v %v %v", o["weight_1"], o["weight_2"], o["weight_3"], o["device_mib_2"]); got != "8 17 17 6950" {
		t.Errorf("refreshed to %s", got)
	}
	if code, errs := swap(); code != 0 {
		t.Errorf("swap after the refresh: %s", errs)
	}
}

// margin_refuses turned on after make: no comparison is equal, on either
// proof path of a swap.
func TestMarginRefusesStopsEveryComparison(t *testing.T) {
	f, url := family(t)
	quickHistory(t)
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	if code, _, errs := runModelTest(t, url, file, "alpha"); code != 0 {
		t.Fatal(errs)
	}
	f.settings["margin_refuses"] = true
	po, err := comparedPlans(t.Context(), &Client{Base: url}, []string{"alpha"}, false, nil) // as swap --record reads it
	if err != nil || po.Equal || len(po.Profiles[0].Differences) != 1 || po.Profiles[0].Differences[0].Field != "margin_refuses" {
		t.Errorf("%v %+v", err, po)
	}
	if code, _, errs := tool(t, "swap", "--api", url, "--profiles", "alpha", "--model-test", file); code != 1 || !strings.Contains(errs, "margin_refuses") {
		t.Errorf("swap: exit %d: %s", code, errs)
	}
}
