// Package cltable writes and checks the CL table of a llama profile script
// (single.star, split.star): the cluster settings the script reads, which
// the twin tool copies from GET /api/config/settings at make time.
//
// No list of keys is kept here. The keys a table holds are the table's own
// (the script file's CL = {...}), and the keys a table must hold are the
// cluster settings (keys of GET /api/config/settings) read off that table
// by the script and by the library code it reaches: the library's
// top-level statements, the functions the script loads, and the library
// functions those name, to the end (scriptKeys, scan.go). A key added to
// the library on a path the script reaches is then either in the script's
// table or refused, never dropped; a use of the table the scan does not
// know is refused too.
//
// The package is not under an internal/ folder of the tool because the
// scheduler's made-twin differential (internal/scheduler,
// r5_made_twin_test.go) makes its twins with ForTwin, the function twin make
// calls; no program but the twin tool links it.
package cltable

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"go.starlark.net/syntax"
)

// LibraryModule is the module a profile script loads the llama library from.
const LibraryModule = "@llama//llama.star"

// Entry is one key of a CL table and its value: a bool or an int64.
type Entry struct {
	Key   string
	Value any
}

func parse(name, src string) (*syntax.File, error) {
	return (&syntax.FileOptions{Set: true, TopLevelControl: true, While: true, Recursion: true, GlobalReassign: true}).Parse(name, src, 0)
}

// Parse is the CL table of a profile script, in the file's order. It fails
// when the script has no top-level CL = {...} of string keys and bool or
// whole-number values.
func Parse(src string) ([]Entry, error) {
	f, err := parse("script.star", src)
	if err != nil {
		return nil, fmt.Errorf("the profile script does not parse: %v", err)
	}
	var table *syntax.DictExpr
	for _, st := range f.Stmts {
		a, ok := st.(*syntax.AssignStmt)
		if !ok || a.Op != syntax.EQ {
			continue
		}
		if id, ok := a.LHS.(*syntax.Ident); ok && id.Name == "CL" {
			if table != nil {
				return nil, fmt.Errorf("the profile script sets CL twice")
			}
			d, ok := a.RHS.(*syntax.DictExpr)
			if !ok {
				return nil, fmt.Errorf("the profile script's CL is not a dict literal")
			}
			table = d
		}
	}
	if table == nil {
		return nil, fmt.Errorf("the profile script has no CL table")
	}
	var out []Entry
	seen := map[string]bool{}
	for _, e := range table.List {
		de := e.(*syntax.DictEntry)
		k, ok := stringLit(de.Key)
		if !ok {
			return nil, fmt.Errorf("the profile script's CL has a key that is not a string")
		}
		if seen[k] {
			return nil, fmt.Errorf("the profile script's CL has %s twice", k)
		}
		seen[k] = true
		v, ok := value(de.Value)
		if !ok {
			return nil, fmt.Errorf("the profile script's CL %s is not True, False or a whole number", k)
		}
		out = append(out, Entry{k, v})
	}
	return out, nil
}

// WithoutTable is src with its CL table emptied, to compare a script but for
// the settings written into it; false when it has no table as write writes it.
func WithoutTable(src string) (string, bool) {
	head, rest, ok := strings.Cut(src, "\nCL = {\n")
	_, tail, end := strings.Cut(rest, "\n}\n")
	return head + "\nCL = {}\n" + tail, ok && end
}

// SameBut: the scripts a and b are the same but for the values their CL
// tables give the keys in but.
func SameBut(a, b string, but []string) bool {
	x, okA := WithoutTable(a)
	y, okB := WithoutTable(b)
	s, errA := Parse(a)
	t, errB := Parse(b)
	if !okA || !okB || errA != nil || errB != nil || x != y || len(s) != len(t) {
		return false
	}
	for i := range s {
		if s[i].Key != t[i].Key || s[i].Value != t[i].Value && !slices.Contains(but, s[i].Key) {
			return false
		}
	}
	return true
}

func stringLit(e syntax.Expr) (string, bool) {
	l, ok := e.(*syntax.Literal)
	if !ok || l.Token != syntax.STRING {
		return "", false
	}
	s, ok := l.Value.(string)
	return s, ok
}

func value(e syntax.Expr) (any, bool) {
	switch x := e.(type) {
	case *syntax.Ident:
		switch x.Name {
		case "True":
			return true, true
		case "False":
			return false, true
		}
	case *syntax.Literal:
		switch v := x.Value.(type) {
		case int64:
			return v, true
		case *big.Int:
			if v.IsInt64() {
				return v.Int64(), true
			}
		}
	case *syntax.UnaryExpr:
		if x.Op == syntax.MINUS {
			if v, ok := value(x.X); ok {
				if n, ok := v.(int64); ok {
					return -n, true
				}
			}
		}
	}
	return nil, false
}

// computedKeys are the keys read off the CL table that are not cluster
// settings, because the code that makes the table computes them. A read of
// any other key the settings do not list is refused. None today: every key
// single.star and split.star reach is a setting. (The library's part for a
// llama-server on the scheduler's machine also reads server_bin, models_dir
// and local_device, which no profile script reaches.)
var computedKeys = map[string]bool{}

// expected sorts the keys src and the library code it reaches read off the
// CL table (use): those its table must hold, which are cluster settings,
// and those that are neither a cluster setting nor a computed key.
func expected(use scriptUse, settings map[string]any) (hold, unknown []string) {
	for _, k := range use.keys {
		if _, ok := settings[k]; ok {
			hold = append(hold, k)
		} else if !computedKeys[k] {
			unknown = append(unknown, k)
		}
	}
	return hold, unknown
}

// check refuses a table that holds a key nothing reads or the settings do
// not have, or lacks a cluster setting that is read.
func check(src string, table []Entry, lib string, settings map[string]any, unused ...string) error {
	use, err := scriptKeys(src, lib)
	if err != nil {
		return err
	}
	use.keys = lessKeys(use.keys, unused)
	read := map[string]bool{}
	for _, k := range use.keys {
		read[k] = true
	}
	has := map[string]bool{}
	for _, e := range table {
		has[e.Key] = true
		if !read[e.Key] {
			return fmt.Errorf("the profile script's CL has %s, which neither the script nor the llama library code it reaches reads: the twin tool does not know it", e.Key)
		}
		if _, ok := settings[e.Key]; !ok {
			return fmt.Errorf("setting %s is not in GET /api/config/settings", e.Key)
		}
	}
	hold, unknown := expected(use, settings)
	for _, k := range hold {
		if !has[k] {
			return fmt.Errorf("the profile script, or the llama library code it reaches, reads the cluster setting %s, and the script's CL table has no %s: a twin would run without it", k, k)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("the profile script, or the llama library code it reaches, reads %s off the CL table, which GET /api/config/settings does not list and the twin tool does not know as a computed key: a twin would run on the library's default for it (a scheduler of another version than this tool?)", strings.Join(unknown, ", "))
	}
	return nil
}

// lessKeys is keys less those in drop.
func lessKeys(keys, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return slices.Contains(drop, k) })
}

// settingValue is settings[k] in the type of the table's default (want):
// a bool for a bool, a whole number for a number.
func settingValue(k string, want any, settings map[string]any) (any, error) {
	v := settings[k]
	if _, ok := want.(bool); ok {
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("setting %s is %v, not true or false like the script's default", k, v)
		}
		return b, nil
	}
	n, ok := wholeNumber(v)
	if !ok {
		return nil, fmt.Errorf("setting %s is %v, not a whole number", k, v)
	}
	return n, nil
}

func wholeNumber(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case float64:
		if x != float64(int64(x)) {
			return 0, false
		}
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

// write is src with its CL table set to the settings: every key of the
// table, in its order, with the setting's value. It refuses as check does,
// and a setting of another type than the table's default.
func write(src, lib string, settings map[string]any, unused ...string) (string, error) {
	table, err := Parse(src)
	if err != nil {
		return "", err
	}
	if err := check(src, table, lib, settings, unused...); err != nil {
		return "", err
	}
	i := strings.Index(src, "\nCL = {\n")
	if i < 0 {
		return "", fmt.Errorf("the profile script's CL table is not written as \"CL = {\" on a line of its own")
	}
	j := strings.Index(src[i+1:], "\n}\n")
	if j < 0 {
		return "", fmt.Errorf("the profile script's CL table has no end")
	}
	var b strings.Builder
	b.WriteString("CL = {\n")
	for _, e := range table {
		v, err := settingValue(e.Key, e.Value, settings)
		if err != nil {
			return "", err
		}
		switch x := v.(type) {
		case bool:
			if x {
				fmt.Fprintf(&b, "    %q: True,\n", e.Key)
			} else {
				fmt.Fprintf(&b, "    %q: False,\n", e.Key)
			}
		default:
			fmt.Fprintf(&b, "    %q: %d,\n", e.Key, x)
		}
	}
	b.WriteString("}")
	out := src[:i+1] + b.String() + src[i+1+j+2:]
	// what was written reads back as the settings, key for key
	back, err := Parse(out)
	if err != nil || len(back) != len(table) {
		return "", fmt.Errorf("the CL table written does not read back (%v)", err)
	}
	for _, e := range back {
		if v, _ := settingValue(e.Key, e.Value, settings); v != e.Value {
			return "", fmt.Errorf("the CL table written reads back %s = %v, not the setting %v", e.Key, e.Value, v)
		}
	}
	return out, nil
}

// ForTwin is the script a twin is made with: src with its CL table set to
// the settings (write), refused when the table it would run on, with
// engine_settings.llama (engine) laid over it, is not the settings
// (Drift). make writes every twin's table with it.
//
// unused names settings that the library code src reaches reads only for a
// placement src never makes, so its table need not hold them. No twin has
// any; a figures run leaves out what is read for the scheduler's own machine.
func ForTwin(src, lib string, settings, engine map[string]any, unused ...string) (string, error) {
	out, err := write(src, lib, settings, unused...)
	if err != nil {
		return "", err
	}
	d, err := Drift(out, lib, settings, engine, unused...)
	if err != nil {
		return "", err
	}
	if len(d) > 0 {
		var s []string
		for _, x := range d {
			s = append(s, fmt.Sprintf("%s: %s (setting %v, the twin would run on %v)", x.Key, x.Why, x.Settings, x.Twin))
		}
		return "", fmt.Errorf("the twin would not run on the settings: %s; make engine_settings.llama agree with the settings, or take the key out of it", strings.Join(s, "; "))
	}
	return out, nil
}

// Diff is one key of a twin's CL table that is not the settings now.
type Diff struct {
	Key      string `json:"key"`
	Settings any    `json:"settings"` // nil: not a setting
	Twin     any    `json:"twin"`     // nil: not in the table
	Why      string `json:"why"`
}

// Drift is how the table a made twin runs on differs from the settings
// now: a value that changed since make, a key the settings no longer have,
// a value engine_settings.llama (engine) lays over the table that is not
// the setting or not of the table's type, or a cluster setting the script
// or the library code it reaches reads that the table lacks. The table a
// twin runs on is, for a script that calls the library's
// cluster_settings(CL) (single.star), its CL table with engine laid over it
// key by key; for one that passes CL on (split.star), its CL table alone,
// whatever engine says. Nothing: what the twin runs on is the settings.
// unused is as in ForTwin.
func Drift(src, lib string, settings, engine map[string]any, unused ...string) ([]Diff, error) {
	table, err := Parse(src)
	if err != nil {
		return nil, err
	}
	use, err := scriptKeys(src, lib)
	if err != nil {
		return nil, err
	}
	use.keys = lessKeys(use.keys, unused)
	if !use.engine {
		engine = nil
	}
	out := []Diff{}
	has := map[string]bool{}
	for _, e := range table {
		has[e.Key] = true
		twin, why := e.Value, "changed since make"
		if ev, ok := engine[e.Key]; ok {
			v, err := settingValue(e.Key, e.Value, engine)
			if err != nil {
				out = append(out, Diff{e.Key, settings[e.Key], ev, fmt.Sprintf("engine_settings.llama sets it to %v, not of the type of the table's %v: the library refuses the load", ev, e.Value)})
				continue
			}
			twin, why = v, fmt.Sprintf("engine_settings.llama sets it over the twin's table (%v)", e.Value)
		}
		sv, ok := settings[e.Key]
		if !ok {
			out = append(out, Diff{e.Key, nil, twin, "not in the settings"})
			continue
		}
		v, err := settingValue(e.Key, e.Value, settings)
		if err != nil {
			out = append(out, Diff{e.Key, sv, twin, err.Error()})
			continue
		}
		if v != twin {
			out = append(out, Diff{e.Key, v, twin, why})
		}
	}
	hold, unknown := expected(use, settings)
	for _, k := range unknown {
		if !has[k] {
			out = append(out, Diff{k, nil, nil, "read by the script or the library code it reaches, not in the settings and not in the twin's CL table"})
		}
	}
	for _, k := range hold {
		if !has[k] {
			out = append(out, Diff{k, settings[k], nil, "read by the script or the library code it reaches, and not in the twin's CL table"})
		}
	}
	return out, nil
}
