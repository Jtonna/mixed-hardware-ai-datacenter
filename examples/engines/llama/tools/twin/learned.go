package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// What a model test's own load taught its twin. When a load's log names
// other buffers than the projection did, the script plans its next load
// with the logged ones (learned_need), as Go does for a kind: llama
// profile. The figure is kept per profile: the built-in side, which has not
// loaded, keeps the projection's, so after its test the twin needs more than
// Go by a known amount. That amount, and no other, is accepted.

// Learned is that amount, from the learnedNeed event of the test's load.
type Learned struct {
	Node  string `json:"node"`
	Build string `json:"build"`
	// LoggedMiB and ProjectedMiB are the event's figures. ProjectedMiB is
	// the sum of the projection's parts, each rounded up (buffers_mib).
	LoggedMiB    int64 `json:"logged_mib"`
	ProjectedMiB int64 `json:"projected_mib"`
	// ReplacedMiB is what the logged figure takes the place of in the need:
	// the projection's own sum (the twin's buffers_device_mib), which may be
	// a few MiB below ProjectedMiB. So the need rises by DeltaMiB,
	// LoggedMiB - ReplacedMiB, not by the difference the event prints.
	ReplacedMiB int64  `json:"replaced_mib"`
	DeltaMiB    int64  `json:"delta_mib"`
	Event       string `json:"event"`
}

func (l *Learned) String() string {
	return fmt.Sprintf("the load logged %d MiB on %s, projected %d; the need rises by %d (logged less the %d MiB it replaces)",
		l.LoggedMiB, l.Node, l.ProjectedMiB, l.DeltaMiB, l.ReplacedMiB)
}

// learnedWarning is the library's self-check warning (self_check in
// lib/llama.star) for a load on one node.
var learnedWarning = regexp.MustCompile(`^the load log disagrees with the memory llama\.cpp projected \((\S+) logged (\d+) MiB, projected (\d+) \(([+-]\d+), tolerance \d+\)\); loads are planned with the logged figures until the llama build changes$`)

// learns: body is a single.star twin, the only one whose learned need is
// known and accepted. The other scripts' twins learn nothing here.
func learns(body map[string]any) bool { return scriptName(obj(body["options"])) == "single.star" }

// learnedFrom reads event e of the test load of twin, whose body is body, on
// node: what it taught, or nil when e is anything else.
func learnedFrom(e historyEvent, twin, node string, body map[string]any) *Learned {
	if !learns(body) || e.Type != "learnedNeed" || e.Severity != "warn" || !strings.Contains(str(e.Data["measure"]), "|"+node+"|") {
		return nil
	}
	l := learnedText(e.Summary, twin, body)
	if l == nil || l.Node != node {
		return nil
	}
	return l
}

// learnedText reads the event's text. A logged figure below the projected
// one is not accepted: the twin would reserve less than Go.
func learnedText(summary, twin string, body map[string]any) *Learned {
	w, ok := strings.CutPrefix(summary, twin+": ")
	m := learnedWarning.FindStringSubmatch(w)
	if !ok || m == nil {
		return nil
	}
	logged, err1 := strconv.ParseInt(m[2], 10, 64)
	projected, err2 := strconv.ParseInt(m[3], 10, 64)
	up, err3 := strconv.ParseInt(m[4], 10, 64)
	replaced, ok := num(obj(body["options"])["buffers_device_mib"])
	if err1 != nil || err2 != nil || err3 != nil || !ok || replaced <= 0 || up <= 0 || logged-projected != up || logged <= replaced {
		return nil
	}
	return &Learned{Node: m[1], Build: launchBuild(body), LoggedMiB: logged, ProjectedMiB: projected, ReplacedMiB: replaced, DeltaMiB: logged - replaced, Event: summary}
}

// learnedOf is what the newest test load of twin that taught anything
// taught it. It counts while body (the twin's now, under either name) runs
// the same llama programs, by digest: the script keeps the figure as long,
// so a new library release does not end it and does not warn again. A line
// an older tool wrote, which failed on the event, has it in its reasons.
func learnedOf(tests []ModelTest, twin string, body map[string]any) *Learned {
	if !learns(body) {
		return nil
	}
	for i := len(tests) - 1; i >= 0; i-- {
		t := &tests[i]
		if t.Twin != twin {
			continue
		}
		l := t.Learned
		for _, w := range t.Why {
			if s, ok := strings.CutPrefix(w, "warn event learnedNeed: "); ok && l == nil {
				l = learnedText(s, twin, body)
			}
		}
		if l == nil {
			continue
		}
		programs := t.Programs[t.Platform]
		if programs == "" || !slices.Contains(strings.Split(str(obj(body["options"])["figures_digests"]), ","), t.Platform+"=files:"+programs) {
			return nil
		}
		if r, _ := num(obj(body["options"])["buffers_device_mib"]); r != l.ReplacedMiB {
			return nil
		}
		return l
	}
	return nil
}

// newestTest is the newest model test of twin itself, nil when it has none.
func newestTest(tests []ModelTest, twin string) *ModelTest {
	for i := len(tests) - 1; i >= 0; i-- {
		if tests[i].Twin == twin {
			return &tests[i]
		}
	}
	return nil
}

// accept takes the device need on l's node out of pc's differences when the
// twin needs exactly DeltaMiB more than Go there, and says so. Any other
// difference stays, a smaller or a larger one of the same need too.
func (l *Learned) accept(pc *PlanCompare) {
	for i, d := range pc.Differences {
		g, ok1 := d.Go.(int64)
		t, ok2 := d.Twin.(int64)
		if d.Field == needField(l.Node) && ok1 && ok2 && t-g == l.DeltaMiB {
			pc.Differences = append(pc.Differences[:i:i], pc.Differences[i+1:]...)
			pc.Notes = append(pc.Notes, fmt.Sprintf("learned need accepted: the twin needs %d MiB on %s, Go %d, %d more; in its model test %s", t, l.Node, g, t-g, l))
			return
		}
	}
}

// needField names the comparison of the device need on node.
func needField(node string) string { return "need on " + node + " (device MiB)" }
