// Package cltable writes and checks the CL table of a llama profile script
// (single.star, split.star): the cluster settings the script reads, which
// the twin tool copies from GET /api/config/settings at make time.
//
// No list of keys is kept here. The keys a table holds are the table's own
// (the script file's CL = {...}), and the keys a table must hold are the
// cluster settings (keys of GET /api/config/settings) read off a value
// named cl (_opt(cl, "<key>", ...), cl.get("<key>"), _dict(cl).get("<key>"),
// cl["<key>"], a key bound by a comprehension over a list of strings
// included) by the script and by the library code it reaches: the
// library's top-level statements, the functions the script loads, and the
// library functions those name, to the end (ScriptKeys). A key added to
// the library on a path the script reaches is then either in the script's
// table or refused, never dropped.
package cltable

import (
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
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

// reads is what a piece of Starlark reads off a value named cl, and the
// names it uses (any of which may be a function it calls).
type reads struct {
	keys  map[string]bool
	names map[string]bool
	bad   []string
}

func newReads() *reads { return &reads{keys: map[string]bool{}, names: map[string]bool{}} }

// scan adds n's cl reads and names to r. A key bound by a comprehension
// over a list of strings (for k in ["a", "b"]) names each string.
func (r *reads) scan(n syntax.Node, bound map[string][]string) {
	syntax.Walk(n, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.Comprehension:
			inner := map[string][]string{}
			for k, v := range bound {
				inner[k] = v
			}
			for _, c := range x.Clauses {
				fc, ok := c.(*syntax.ForClause)
				if !ok {
					r.scan(c, inner)
					continue
				}
				r.scan(fc.X, inner)
				id, ok := fc.Vars.(*syntax.Ident)
				l, ok2 := fc.X.(*syntax.ListExpr)
				if !ok || !ok2 {
					continue
				}
				var ss []string
				all := true
				for _, e := range l.List {
					s, ok := stringLit(e)
					all = all && ok
					ss = append(ss, s)
				}
				if all {
					inner[id.Name] = ss
				}
			}
			r.scan(x.Body, inner)
			return false
		case *syntax.CallExpr:
			var arg syntax.Expr
			switch fn := x.Fn.(type) {
			case *syntax.Ident:
				if fn.Name == "_opt" && len(x.Args) >= 2 && isCL(x.Args[0]) {
					arg = x.Args[1]
				}
			case *syntax.DotExpr:
				if fn.Name.Name == "get" && len(x.Args) >= 1 && isCL(fn.X) {
					arg = x.Args[0]
				}
			}
			if arg != nil {
				r.name(arg, bound, x)
			}
		case *syntax.IndexExpr:
			if isCL(x.X) {
				r.name(x.Y, bound, x)
			}
		case *syntax.Ident:
			// a call, or a function passed by name (sorted(xs, key = f))
			r.names[x.Name] = true
		}
		return true
	})
}

func (r *reads) name(e syntax.Expr, bound map[string][]string, at syntax.Node) {
	if s, ok := stringLit(e); ok {
		r.keys[s] = true
		return
	}
	if id, ok := e.(*syntax.Ident); ok {
		if ss, ok := bound[id.Name]; ok {
			for _, s := range ss {
				r.keys[s] = true
			}
			return
		}
	}
	start, _ := at.Span()
	r.bad = append(r.bad, fmt.Sprintf("line %d", start.Line))
}

// isCL: e is the value cl, or _dict(cl).
func isCL(e syntax.Expr) bool {
	switch x := e.(type) {
	case *syntax.Ident:
		return x.Name == "cl"
	case *syntax.CallExpr:
		if fn, ok := x.Fn.(*syntax.Ident); ok && fn.Name == "_dict" && len(x.Args) == 1 {
			return isCL(x.Args[0])
		}
	}
	return false
}

// ScriptKeys is every key read off a value named cl by the script src and
// by the llama library's code the script reaches: the library's top-level
// statements, the functions the script loads from LibraryModule, and every
// library function those name, to the end. Sorted. It fails on a read
// whose key it cannot name (a computed key), so a key cannot be missed by
// being spelled another way.
func ScriptKeys(src, lib string) ([]string, error) {
	lf, err := parse("llama.star", lib)
	if err != nil {
		return nil, fmt.Errorf("the library does not parse: %v", err)
	}
	sf, err := parse("script.star", src)
	if err != nil {
		return nil, fmt.Errorf("the profile script does not parse: %v", err)
	}
	all := newReads()
	defs := map[string]*reads{}
	for _, st := range lf.Stmts {
		if d, ok := st.(*syntax.DefStmt); ok {
			r := newReads()
			for _, b := range d.Body {
				r.scan(b, map[string][]string{})
			}
			defs[d.Name.Name] = r
			continue
		}
		all.scan(st, map[string][]string{}) // runs at load
	}
	var todo []string
	for k := range all.names {
		todo = append(todo, k)
	}
	for _, st := range sf.Stmts {
		if ld, ok := st.(*syntax.LoadStmt); ok && ld.ModuleName() == LibraryModule {
			for _, id := range ld.From {
				todo = append(todo, id.Name)
			}
			continue
		}
		all.scan(st, map[string][]string{})
	}
	seen := map[string]bool{}
	for len(todo) > 0 {
		n := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		r, ok := defs[n]
		if !ok || seen[n] {
			continue
		}
		seen[n] = true
		for k := range r.keys {
			all.keys[k] = true
		}
		all.bad = append(all.bad, r.bad...)
		for c := range r.names {
			todo = append(todo, c)
		}
	}
	if len(all.bad) > 0 {
		return nil, fmt.Errorf("the profile script or the llama library code it reaches reads cl with a key that is not a string literal (%s): the twin tool cannot tell which cluster settings it uses", strings.Join(all.bad, ", "))
	}
	out := make([]string, 0, len(all.keys))
	for k := range all.keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// Expected is the keys src's CL table must hold: the cl keys it and the
// library code it reaches read (ScriptKeys) that are cluster settings.
func Expected(src, lib string, settings map[string]any) ([]string, error) {
	keys, err := ScriptKeys(src, lib)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range keys {
		if _, ok := settings[k]; ok {
			out = append(out, k)
		}
	}
	return out, nil
}

// check refuses a table that holds a key nothing reads or the settings do
// not have, or lacks a cluster setting that is read.
func check(src string, table []Entry, lib string, settings map[string]any) error {
	keys, err := ScriptKeys(src, lib)
	if err != nil {
		return err
	}
	read := map[string]bool{}
	for _, k := range keys {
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
	for _, k := range keys {
		if _, ok := settings[k]; ok && !has[k] {
			return fmt.Errorf("the profile script, or the llama library code it reaches, reads the cluster setting %s, and the script's CL table has no %s: a twin would run without it", k, k)
		}
	}
	return nil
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

// Write is src with its CL table set to the settings: every key of the
// table, in its order, with the setting's value. It refuses as check does,
// and a setting of another type than the table's default.
func Write(src, lib string, settings map[string]any) (string, error) {
	table, err := Parse(src)
	if err != nil {
		return "", err
	}
	if err := check(src, table, lib, settings); err != nil {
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
// the settings (Write), refused when the table it would run on, with
// engine_settings.llama (engine) laid over it, is not the settings
// (Drift). make writes every twin's table with it.
func ForTwin(src, lib string, settings, engine map[string]any) (string, error) {
	out, err := Write(src, lib, settings)
	if err != nil {
		return "", err
	}
	d, err := Drift(out, lib, settings, engine)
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
// twin runs on is its CL table with engine laid over it key by key, the
// library's cluster_settings(CL) (llama.star). Nothing: what the twin runs
// on is the settings.
func Drift(src, lib string, settings, engine map[string]any) ([]Diff, error) {
	table, err := Parse(src)
	if err != nil {
		return nil, err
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
	exp, err := Expected(src, lib, settings)
	if err != nil {
		return nil, err
	}
	for _, k := range exp {
		if !has[k] {
			out = append(out, Diff{k, settings[k], nil, "read by the script or the library code it reaches, and not in the twin's CL table"})
		}
	}
	return out, nil
}
