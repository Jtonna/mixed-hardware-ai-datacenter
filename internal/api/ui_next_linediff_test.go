package api

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// What a change of a text of several lines shows (core/linediff.js): the
// changed lines with three unchanged ones around them, each with its number,
// and how many lines are left out.
func TestUILineDiff(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	_, here, _, _ := runtime.Caller(0)
	mod := "file:///" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(filepath.Dir(here), "ui", "next", "core", "linediff.js")), "/")
	long := func(edit func([]string) []string) string {
		l := make([]string, 20)
		for i := range l {
			l[i] = fmt.Sprint("l", i+1)
		}
		return strings.Join(edit(l), "\n") + "\n"
	}
	same := func(l []string) []string { return l }
	set := func(i int, v string) func([]string) []string { return func(l []string) []string { l[i] = v; return l } }
	for _, c := range []struct{ name, old, new, want string }{
		{"one changed line", long(same), long(set(9, "X")), "gap6 7:l7 8:l8 9:l9 -10:l10 +10:X 11:l11 12:l12 13:l13 gap7"},
		{"the first line", long(same), long(set(0, "X")), "-1:l1 +1:X 2:l2 3:l3 4:l4 gap16"},
		{"the last line", long(same), long(set(19, "X")), "gap16 17:l17 18:l18 19:l19 -20:l20 +20:X"},
		{"an added block", long(same), long(func(l []string) []string {
			return append(append(append([]string{}, l[:10]...), "A", "B"), l[10:]...)
		}), "gap7 8:l8 9:l9 10:l10 +11:A +12:B 13:l11 14:l12 15:l13 gap7"},
		{"a removed block", long(same), long(func(l []string) []string { return append(append([]string{}, l[:9]...), l[11:]...) }),
			"gap6 7:l7 8:l8 9:l9 -10:l10 -11:l11 10:l12 11:l13 12:l14 gap6"},
		{"two changes with one line between their surroundings", long(same), long(func(l []string) []string { l[4], l[12] = "X", "Y"; return l }),
			"1:l1 2:l2 3:l3 4:l4 -5:l5 +5:X 6:l6 7:l7 8:l8 9:l9 10:l10 11:l11 12:l12 -13:l13 +13:Y 14:l14 15:l15 16:l16 gap4"},
		{"no line break at the end, before and after", "a\nb", "a\nc", "1:a -2:b +2:c"},
		{"the line break at the end goes", "a\nb\n", "a\nb", "1:a -2:b +2:b(no line break at the end)"},
		{"the line break at the end comes with a line", "a\nb", "a\nb\nc\n", "1:a -2:b(no line break at the end) +2:b +3:c"},
		{"one line to many", "a", "b\na\nc\n", "-1:a(no line break at the end) +1:b +2:a +3:c"},
		{"many lines to none", "a\nb\n", "", "-1:a -2:b"},
		{"the kind of line break", "a\r\nb\r\n", "a\nb\n", "-1:a(Windows line break) -2:b(Windows line break) +1:a +2:b"},
		{"nothing changed", "a\nb\nc\n", "a\nb\nc\n", "gap3"},
	} {
		in, _ := json.Marshal([]string{c.old, c.new})
		out, err := exec.Command(node, "--input-type=module", "-e", "import { lineDiff } from '"+mod+"';\nconsole.log(lineDiff(..."+string(in)+
			").map(r => r.kind === 'gap' ? 'gap' + r.count : r.kind.trim() + r.line + ':' + r.text + (r.note ? '(' + r.note + ')' : '')).join(' '))").CombinedOutput()
		if got := strings.TrimSpace(string(out)); err != nil || got != c.want {
			t.Errorf("%s: %v\ngot  %s\nwant %s", c.name, err, got, c.want)
		}
	}
	// a changed part too large to compare is shown as replaced, the line both
	// have in its middle too
	out, err := exec.Command(node, "--input-type=module", "-e", "import { lineDiff } from '"+mod+`';
const t = (n, x) => Array.from({length: n}, (_, i) => x + i).join('\n'), r = lineDiff('same\n' + t(2500, 'a') + '\nboth\n' + t(2500, 'c'), 'same\n' + t(2500, 'b') + '\nboth\n' + t(2500, 'd'));
console.log(r.length, r.filter(x => x.kind === '-').length, r.filter(x => x.kind === '+').length)`).CombinedOutput()
	if got := strings.TrimSpace(string(out)); err != nil || got != "10003 5001 5001" {
		t.Errorf("a large change: %v %s", err, got)
	}
}

// scripts/ui-fixture-draw.mjs draws every state fx-script-editor.js has.
func TestUIFixtureDrawListsEveryState(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	scripts := filepath.Join("..", "..", "scripts")
	out, err := exec.Command(node, filepath.Join(scripts, "ui-fixture-draw.mjs"), "--list").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	listed := strings.Fields(string(out))
	src, err := os.ReadFile(filepath.Join(scripts, "ui-fixture", "fx-script-editor.js"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	route := regexp.MustCompile(`(?m)^const ROUTE = \{(.*)\};`).FindStringSubmatch(text)[1]
	states := map[string]bool{"opened": true}
	for _, m := range regexp.MustCompile(`(\w+): '`).FindAllStringSubmatch(route, -1) {
		states[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`(?m)^  '?([\w-]+)'?: (?:async|edit|check)`).FindAllStringSubmatch(text, -1) {
		states[m[1]] = true
	}
	for _, s := range regexp.MustCompile(`(\w+): check\b`).FindAllStringSubmatch(text, -1) {
		states[s[1]] = true
	}
	for _, s := range listed {
		if !states[s] {
			t.Errorf("%s is listed and has no state", s)
		}
		delete(states, s)
	}
	if len(states) > 0 {
		t.Errorf("not drawn: %v", states)
	}
}
