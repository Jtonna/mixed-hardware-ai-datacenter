// Package cltable writes and checks the CL table of a llama profile script
// (single.star, group-split.star, split.star): the settings the script reads.
// The twin tool fills it when it makes a profile, from engine_settings.llama
// and, for a key that is not there, from GET /api/config/settings (InForce).
// A key in neither keeps the script's own value, Potluck's default.
//
// No list of keys is kept here. The keys a table holds are the table's own
// (the script file's CL = {...}), and the keys a table must hold are the
// settings (InForce) read off that table
// by the script and by the library code it reaches: the library's
// top-level statements, the functions the script loads, and the library
// functions those name, to the end (scriptKeys, scan.go). A key added to
// the library on a path the script reaches is then either in the script's
// table or refused, never dropped; a use of the table the scan does not
// know is refused too.
//
// The package is not under an internal/ folder of the tool because the
// scheduler's made-twin differential (internal/scheduler,
// r5_made_twin_test.go) makes its twins with ForTwin; no program but the
// twin tool links it.
package cltable

import (
	"encoding/json"
	"fmt"
	"maps"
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

// computedKeys are the keys read off the CL table that are not settings,
// because the code that makes the table computes them. A read of any other key
// that neither the table nor the settings have is refused. None today: every
// key single.star and split.star reach is a setting. (The library's part for a
// llama-server on the scheduler's machine also reads server_bin, models_dir
// and local_device, which no profile script reaches.)
var computedKeys = map[string]bool{}

// expected sorts the keys src and the library code it reaches read off the
// CL table (use): those its table must hold, which are settings, and those
// that are neither a setting nor a computed key.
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

// check refuses a table that holds a key nothing reads, or lacks one that is
// read.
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
	}
	hold, unknown := expected(use, settings)
	for _, k := range hold {
		if !has[k] {
			return fmt.Errorf("the profile script, or the llama library code it reaches, reads the setting %s, and the script's CL table has no %s: a profile would run without it", k, k)
		}
	}
	unknown = slices.DeleteFunc(unknown, func(k string) bool { return has[k] })
	if len(unknown) > 0 {
		return fmt.Errorf("the profile script, or the llama library code it reaches, reads %s off the CL table, which neither the table nor engine_settings.llama nor GET /api/config/settings has, and which the twin tool does not know as a computed key: a profile would run on the library's default for it (a library of another version than the script?)", strings.Join(unknown, ", "))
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
// table, in its order, with the setting's value, or its own where the
// settings do not have the key. It refuses as check does,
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
	want := map[string]any{}
	for _, e := range table {
		v := e.Value
		if _, ok := settings[e.Key]; ok {
			if v, err = settingValue(e.Key, e.Value, settings); err != nil {
				return "", err
			}
		}
		want[e.Key] = v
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
		if v := want[e.Key]; v != e.Value {
			return "", fmt.Errorf("the CL table written reads back %s = %v, not the setting %v", e.Key, e.Value, v)
		}
	}
	return out, nil
}

// InForce are the settings a llama profile is made with and checked
// against: engine_settings.llama (engine), and for a key that is not there
// the cluster setting of the same name (settings, GET /api/config/settings).
// margin_measured_mib and worker_model_dir can be in both places: the
// scheduler goes on using its own copy, a profile script the engine's.
func InForce(settings, engine map[string]any) map[string]any {
	out := map[string]any{}
	maps.Copy(out, settings)
	maps.Copy(out, engine)
	return out
}

// ForTwin is the script a profile is made with: src with its CL table set to
// the settings in force (InForce, write). A script that reads
// engine_settings.llama then runs on the same values, one that does not on
// its table.
//
// unused names settings that the library code src reaches reads only for a
// placement src never makes, so its table need not hold them. A figures run
// leaves out what is read for the scheduler's own machine.
func ForTwin(src, lib string, settings, engine map[string]any, unused ...string) (string, error) {
	return write(src, lib, InForce(settings, engine), unused...)
}

// Diff is one key of a profile's CL table that is not the settings now.
type Diff struct {
	Key      string `json:"key"`
	Settings any    `json:"settings"` // nil: not a setting
	Twin     any    `json:"twin"`     // the profile's; nil: not in its table
	Why      string `json:"why"`
}

// LaysEngineOver: the script src lays engine_settings.llama over its CL
// table (the library's cluster_settings), so it runs on the values there.
func LaysEngineOver(src string) bool { return strings.Contains(src, "cluster_settings(") }

// OtherValue is the Why of a Changed value of the table's type; any other Why
// says that the type is wrong, and cluster_settings refuses that load.
const OtherValue = "not the value of the profile's CL table"

// Changed are the values of engine_settings.llama (engine) that are not
// those of src's own CL table, in the table's order.
func Changed(src string, engine map[string]any) ([]Diff, error) {
	table, err := Parse(src)
	if err != nil {
		return nil, err
	}
	var out []Diff
	for _, e := range table {
		ev, ok := engine[e.Key]
		if !ok {
			continue
		}
		if v, err := settingValue(e.Key, e.Value, engine); err != nil {
			out = append(out, Diff{e.Key, ev, e.Value, err.Error()})
		} else if v != e.Value {
			out = append(out, Diff{e.Key, v, e.Value, OtherValue})
		}
	}
	return out, nil
}

// Drift is how the settings a made profile runs on differ from those in
// force now (InForce): a value of its CL table that changed since it was
// written, a value of engine_settings.llama (engine) that is not of the
// table's type, or a setting the script or the library code it reaches
// reads that the table lacks. A script that calls the library's
// cluster_settings(CL) runs on its CL table with engine laid over it key by
// key; one that passes CL on (a copy of split.star from before it read
// engine_settings.llama) runs on its CL table alone, whatever engine says. A
// key in neither place is the table's alone and never drifts. unused is as
// in ForTwin.
func Drift(src, lib string, settings, engine map[string]any, unused ...string) ([]Diff, error) {
	settings = InForce(settings, engine)
	table, err := Parse(src)
	if err != nil {
		return nil, err
	}
	use, err := scriptKeys(src, lib)
	if err != nil {
		return nil, err
	}
	use.keys = lessKeys(use.keys, unused)
	out := []Diff{}
	has := map[string]bool{}
	for _, e := range table {
		has[e.Key] = true
		sv, ok := settings[e.Key]
		if !ok {
			continue
		}
		v, err := settingValue(e.Key, e.Value, settings)
		_, laid := engine[e.Key]
		laid = laid && use.engine
		switch {
		case err != nil && laid:
			out = append(out, Diff{e.Key, sv, sv, fmt.Sprintf("engine_settings.llama sets it to %v, not of the type of the table's %v: the library refuses the load", sv, e.Value)})
		case err != nil:
			out = append(out, Diff{e.Key, sv, e.Value, err.Error()})
		case laid: // it runs on the value in force
		case v != e.Value:
			out = append(out, Diff{e.Key, v, e.Value, "changed since the table was written"})
		}
	}
	hold, unknown := expected(use, settings)
	for _, k := range unknown {
		if !has[k] {
			out = append(out, Diff{k, nil, nil, "read by the script or the library code it reaches, not in the settings and not in the profile's CL table"})
		}
	}
	for _, k := range hold {
		if !has[k] {
			out = append(out, Diff{k, settings[k], nil, "read by the script or the library code it reaches, and not in the profile's CL table"})
		}
	}
	return out, nil
}
