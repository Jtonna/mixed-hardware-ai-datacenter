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
const learnedText5194 = "alpha: the load log disagrees with the memory llama.cpp projected (node-1 logged 5194 MiB, projected 5029 (+165, tolerance 50)); loads are planned with the logged figures until the llama build changes"

// learning is a family whose alpha learns at its first load: from then on
// its plan needs `after` MiB, and the load warns with text.
func learning(t *testing.T, text string, after int, edit func(e map[string]any)) (*fakeAPI, string) {
	t.Helper()
	f, url := family(t)
	need := func(plan map[string]any, mib int) { obj(list(obj(plan["script"])["roles"])[0])["device_mib"] = mib }
	need(f.plans["alpha"], 6436)
	opts := obj(f.profiles["alpha"]["options"])
	opts["device_mib"], opts["buffers_mib"], opts["buffers_device_mib"] = 6436, 5029, 5027
	f.onLoad = func() {
		need(f.plans["alpha"], after)
		if text == "" {
			return
		}
		w := strings.TrimPrefix(text, "alpha: ")
		e := map[string]any{"ts": f.events[len(f.events)-1]["ts"], "type": "learnedNeed", "severity": "warn", "profile": "alpha",
			"nodes": []string{"node-1"}, "summary": text, "data": map[string]any{"measure": "llama/x/c65536/0|node-1|llama@files:d1c", "warning": w}}
		if edit != nil {
			edit(e)
		}
		f.events = append(f.events, e)
	}
	return f, url
}

// A load that teaches its profile more than was projected passes its test with
// a note.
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
	f.peaks = map[string]string{"node-1": fmt.Sprintf(`{"node": "node-1", "reduced_by": "alpha", "reduced": {"v": %s, "self_check": {"marked": true, "in_force_mib": {"node-1": 5194}}}}`, reducedVersion(t))}
	pl, err := runTwin(t, f.profiles["alpha"], f, "b1")
	if err != nil || pl.Roles[0].Needs.DeviceMiB != 6603 {
		t.Fatalf("the script's own need: %v %+v", err, pl.Roles)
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
		"another profile's words":               {strings.Replace(learnedText5194, "alpha", "beta--script", 1), nil},
		"another warning":                       {"alpha: the log names a checkpoint of 200 MiB, 100 expected", nil},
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

// A learned need only goes up: a logged figure above the projected one but below
// the one it replaces fails the test.
func TestALearnedNeedOnlyGoesUp(t *testing.T) {
	quickHistory(t)
	f, url := learning(t, learnedText5194, 6430, nil)
	obj(f.profiles["alpha"]["options"])["buffers_device_mib"] = 5200 // logged 5194, projected 5029
	file := filepath.Join(t.TempDir(), "tests.jsonl")
	code, v, errs := runModelTest(t, url, file, "alpha")
	if code != 1 || v["pass"] != false || v["learned"] != nil || !strings.Contains(errs, "learnedNeed") {
		t.Fatalf("test: exit %d: %s %v", code, errs, v)
	}
}

// Only a single.star profile's learned need is known: the same event of a group
// or a fixed split is a fault.
func TestOnlySingleStarLearns(t *testing.T) {
	event := historyEvent{Type: "learnedNeed", Severity: "warn", Summary: learnedText5194, Data: map[string]any{"measure": "llama/x/c32768/0|node-1|llama@files:d1c"}}
	for want, more := range map[string]map[string]any{
		"single.star": {}, "split.star": {"weight_1": 1}, "group-split.star": {"weight_1": 1, "group_platform": "linux-x86_64-cuda"},
	} {
		opts := map[string]any{"buffers_device_mib": int64(5027)}
		maps.Copy(opts, more)
		if got := scriptName(opts); got != want {
			t.Fatalf("the options are %s's, want %s", got, want)
		}
		if l := learnedFrom(event, "alpha", "node-1", map[string]any{"options": opts}); (l != nil) != (want == "single.star") {
			t.Errorf("%s: learned %v", want, l)
		}
	}
}
