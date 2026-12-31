package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// What a model test's own load taught its profile. When a load's log names
// other buffers than the figures do, the script plans its next load with the
// logged ones (learned_need) and says so in a warning. That warning is a note
// in the test, not a fault, when it raises the need.

// Learned is by how much, from the learnedNeed event of the test's load.
type Learned struct {
	Node  string `json:"node"`
	Build string `json:"build"`
	// LoggedMiB and ProjectedMiB are the event's figures. ProjectedMiB is
	// the sum of the projection's parts, each rounded up (buffers_mib).
	LoggedMiB    int64 `json:"logged_mib"`
	ProjectedMiB int64 `json:"projected_mib"`
	// ReplacedMiB is what the logged figure takes the place of in the need:
	// the projection's own sum (the profile's buffers_device_mib), which may be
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

// learns: body runs single.star, the only script whose learned need is known
// here.
func learns(body map[string]any) bool { return scriptName(obj(body["options"])) == "single.star" }

// scriptName is the script a profile with these options runs.
func scriptName(opts map[string]any) string {
	switch {
	case opts["group_platform"] != nil:
		return "group-split.star"
	case opts["weight_1"] != nil:
		return "split.star"
	}
	return "single.star"
}

// learnedFrom reads event e of the test load of the profile twin, whose body is body, on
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
// one is a fault, not a note.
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
