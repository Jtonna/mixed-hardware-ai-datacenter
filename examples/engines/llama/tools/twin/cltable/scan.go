package cltable

import (
	"fmt"
	"sort"
	"strings"

	"go.starlark.net/syntax"
)

// The scan of what a profile script and the library code it reaches read
// off the CL table. It is an escape check, not a search for known reads:
// the table (funcs.table) may stand only where the scan knows what becomes
// of it, and any other place is an error naming the line, so a read
// written in a way the scan does not know stops the tool instead of being
// missed.

// funcs is what the scan knows of the functions a piece of Starlark calls.
type funcs struct {
	// params is the place of a function's positional parameter cl (or, in
	// a script, CL), -1 when it has none.
	params map[string]int
	// alias is a script's names of what it loads from the library.
	alias map[string]string
	// script: CL is the table too.
	script bool
}

func (f *funcs) isName(n string) bool { return n == "cl" || f.script && n == "CL" }

// libName is the library's name of a function called as n.
func (f *funcs) libName(n string) string {
	if a, ok := f.alias[n]; ok {
		return a
	}
	return n
}

// table: e is the CL table, or the settings made from it: cl (CL in a
// script), _dict(cl), cl or {}, cluster_settings(CL), or a copy stored
// under the key "cl" and taken out again (live.get("cl"), live["cl"],
// _opt(live, "cl", {}), live.cl).
func (f *funcs) table(e syntax.Expr) bool {
	switch x := e.(type) {
	case *syntax.ParenExpr:
		return f.table(x.X)
	case *syntax.Ident:
		return f.isName(x.Name)
	case *syntax.DotExpr:
		return x.Name.Name == "cl"
	case *syntax.IndexExpr:
		return isLit(x.Y, "cl")
	case *syntax.BinaryExpr:
		d, ok := x.Y.(*syntax.DictExpr)
		return x.Op == syntax.OR && ok && len(d.List) == 0 && f.table(x.X)
	case *syntax.CallExpr:
		switch fn := x.Fn.(type) {
		case *syntax.Ident:
			switch f.libName(fn.Name) {
			case "_dict", "cluster_settings":
				return len(x.Args) == 1 && f.table(x.Args[0])
			case "_opt":
				return len(x.Args) >= 2 && isLit(x.Args[1], "cl")
			}
		case *syntax.DotExpr:
			return fn.Name.Name == "get" && len(x.Args) >= 1 && isLit(x.Args[0], "cl")
		}
	}
	return false
}

func isLit(e syntax.Expr, want string) bool {
	s, ok := stringLit(e)
	return ok && s == want
}

func isKeyword(e syntax.Expr) bool {
	b, ok := e.(*syntax.BinaryExpr)
	return ok && b.Op == syntax.EQ
}

func isStar(e syntax.Expr) bool {
	u, ok := e.(*syntax.UnaryExpr)
	return ok && (u.Op == syntax.STAR || u.Op == syntax.STARSTAR)
}

// tableParam is the place of d's positional parameter named cl (or CL in a
// script), -1 when it has none.
func (f *funcs) tableParam(d *syntax.DefStmt) int {
	for i, p := range d.Params {
		if isStar(p) {
			break
		}
		if b, ok := p.(*syntax.BinaryExpr); ok {
			p = b.X
		}
		if id, ok := p.(*syntax.Ident); ok && f.isName(id.Name) {
			return i
		}
	}
	return -1
}

// reads is what a piece of Starlark reads off the table, and the names it
// uses (any of which may be a function it calls).
type reads struct {
	f     *funcs
	keys  map[string]bool
	names map[string]bool
	bad   []string             // reads whose key is not known
	uses  []string             // uses of the table that are not known
	known map[syntax.Node]bool // the table's places (and names) accounted for
	// plain and laid count a script's uses of CL as it is, and of
	// cluster_settings(CL): engine_settings.llama laid over it.
	plain, laid int
}

func newReads(f *funcs) *reads {
	return &reads{f: f, keys: map[string]bool{}, names: map[string]bool{}, known: map[syntax.Node]bool{}}
}

// allow marks e, the table, as standing in a known place, and with it the
// table e is made from.
func (r *reads) allow(e syntax.Expr) {
	r.known[e] = true
	switch x := e.(type) {
	case *syntax.Ident:
		if r.f.script && x.Name == "CL" {
			r.plain++
		}
	case *syntax.ParenExpr:
		r.allow(x.X)
	case *syntax.BinaryExpr: // cl or {}
		r.allow(x.X)
	case *syntax.CallExpr: // _dict(cl), cluster_settings(CL)
		fn, ok := x.Fn.(*syntax.Ident)
		if !ok || len(x.Args) != 1 {
			return
		}
		was := r.plain
		r.allow(x.Args[0])
		if r.f.libName(fn.Name) == "cluster_settings" {
			r.laid, r.plain = r.laid+r.plain-was, was
		}
	}
}

// binds marks the names e binds (an assignment's left side, a loop's
// variables, a parameter): not uses.
func (r *reads) binds(e syntax.Expr) {
	switch x := e.(type) {
	case *syntax.Ident:
		r.known[x] = true
	case *syntax.ParenExpr:
		r.binds(x.X)
	case *syntax.TupleExpr:
		for _, y := range x.List {
			r.binds(y)
		}
	case *syntax.ListExpr:
		for _, y := range x.List {
			r.binds(y)
		}
	case *syntax.BinaryExpr: // a parameter with a default
		r.binds(x.X)
	case *syntax.UnaryExpr: // *args, **kwargs
		if x.X != nil {
			r.binds(x.X)
		}
	}
}

// call marks the known places of the table in a call and adds the key the
// call reads.
func (r *reads) call(x *syntax.CallExpr, bound map[string][]string) {
	for _, a := range x.Args {
		if isKeyword(a) {
			r.known[a.(*syntax.BinaryExpr).X] = true // the parameter's name
		}
	}
	switch fn := x.Fn.(type) {
	case *syntax.DotExpr:
		if fn.Name.Name == "get" && len(x.Args) >= 1 && r.f.table(fn.X) {
			r.allow(fn.X)
			r.key(x.Args[0], bound, x)
		}
	case *syntax.Ident:
		if r.f.libName(fn.Name) == "_opt" {
			if len(x.Args) >= 2 && r.f.table(x.Args[0]) {
				r.allow(x.Args[0])
				r.key(x.Args[1], bound, x)
			}
			return
		}
		place, ok := r.f.params[fn.Name]
		if !ok {
			return
		}
		for i, a := range x.Args {
			if isStar(a) {
				return // the places after it are not known
			}
			if i == place && r.f.table(a) {
				r.allow(a)
			}
		}
	}
}

// key adds the setting a read names.
func (r *reads) key(e syntax.Expr, bound map[string][]string, read syntax.Node) {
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
	r.bad = append(r.bad, where(read))
}

// where is n's place, file:line:column.
func where(n syntax.Node) string {
	start, _ := n.Span()
	return start.String()
}

// scan adds n's reads of the table, its unknown uses and its names to r. A
// key bound by a comprehension over a list of strings (for k in ["a",
// "b"]) names each string.
func (r *reads) scan(n syntax.Node, bound map[string][]string) {
	syntax.Walk(n, func(n syntax.Node) bool {
		if e, ok := n.(syntax.Expr); ok && !r.known[e] && r.f.table(e) {
			r.uses = append(r.uses, where(e))
			r.allow(e) // said once
		}
		switch x := n.(type) {
		case *syntax.WhileStmt: // syntax.Walk does not know it
			r.scan(x.Cond, bound)
			for _, st := range x.Body {
				r.scan(st, bound)
			}
			return false
		case *syntax.Comprehension:
			r.comprehension(x, bound)
			return false
		case *syntax.AssignStmt:
			if x.Op != syntax.EQ {
				break
			}
			r.binds(x.LHS)
			if id, ok := x.LHS.(*syntax.Ident); ok && r.f.isName(id.Name) && r.f.table(x.RHS) {
				r.allow(x.RHS) // the table again, under a name the scan follows
			}
			if ix, ok := x.LHS.(*syntax.IndexExpr); ok && r.f.table(ix.X) {
				r.uses = append(r.uses, where(ix)) // a write
			}
		case *syntax.ForStmt:
			r.binds(x.Vars)
		case *syntax.DefStmt:
			for _, p := range x.Params {
				r.binds(p)
			}
		case *syntax.LambdaExpr:
			for _, p := range x.Params {
				r.binds(p)
			}
		case *syntax.DotExpr:
			r.known[x.Name] = true
		case *syntax.CallExpr:
			r.call(x, bound)
		case *syntax.IndexExpr:
			if r.f.table(x.X) {
				r.allow(x.X)
				r.key(x.Y, bound, x)
			}
		case *syntax.Ident:
			// a call, or a function passed by name (sorted(xs, key = f))
			r.names[x.Name] = true
		}
		return true
	})
}

func (r *reads) comprehension(x *syntax.Comprehension, bound map[string][]string) {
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
		if !ok {
			continue
		}
		delete(inner, id.Name)
		l, ok := fc.X.(*syntax.ListExpr)
		if !ok {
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
}

// defsOf is a file's top-level functions. A function defined twice is
// refused: a call may run either body.
func defsOf(name string, file *syntax.File) (map[string]*syntax.DefStmt, error) {
	out := map[string]*syntax.DefStmt{}
	for _, st := range file.Stmts {
		if d, ok := st.(*syntax.DefStmt); ok {
			if out[d.Name.Name] != nil {
				return nil, fmt.Errorf("%s defines %s twice: the twin tool cannot tell which one runs", name, d.Name.Name)
			}
			out[d.Name.Name] = d
		}
	}
	return out, nil
}

// scriptUse is what a script does with its CL table.
type scriptUse struct {
	keys []string // every key read off it (scriptKeys), sorted
	// engine: the script runs on cluster_settings(CL), so
	// engine_settings.llama counts over the table; else on CL as it is.
	engine bool
}

// scriptKeys is every key read off the CL table by the script src and by
// the llama library's code the script reaches: the library's top-level
// statements, the functions the script loads from LibraryModule, and every
// library function those name, to the end. It fails on a read
// whose key it cannot name (a computed key), on any use of the table that
// is not a read it knows (another name for it, a copy, a loop over it, a
// function that takes it as another parameter than cl, a keyword
// argument), and on code of another module, so a key cannot be missed by
// being spelled another way; and on a script that uses CL both as it is
// and through cluster_settings, which runs on two tables.
func scriptKeys(src, lib string) (scriptUse, error) {
	var none scriptUse
	lf, err := parse("llama.star", lib)
	if err != nil {
		return none, fmt.Errorf("the library does not parse: %v", err)
	}
	sf, err := parse("script.star", src)
	if err != nil {
		return none, fmt.Errorf("the profile script does not parse: %v", err)
	}
	ldefs, err := defsOf("the llama library", lf)
	if err != nil {
		return none, err
	}
	sdefs, err := defsOf("the profile script", sf)
	if err != nil {
		return none, err
	}
	inLib := &funcs{params: map[string]int{}}
	for n, d := range ldefs {
		inLib.params[n] = inLib.tableParam(d)
	}
	inScript := &funcs{params: map[string]int{}, alias: map[string]string{}, script: true}

	keys := map[string]bool{}
	var bad, uses, todo []string
	add := func(r *reads) {
		for k := range r.keys {
			keys[k] = true
		}
		bad, uses = append(bad, r.bad...), append(uses, r.uses...)
	}

	// what runs when the library is loaded
	top := newReads(inLib)
	for _, st := range lf.Stmts {
		switch x := st.(type) {
		case *syntax.DefStmt: // scanned when reached
		case *syntax.LoadStmt:
			return none, fmt.Errorf("the llama library loads %s, which the twin tool does not read", x.ModuleName())
		default:
			top.scan(st, map[string][]string{})
		}
	}
	add(top)
	for n := range top.names {
		todo = append(todo, n)
	}

	// the script, all of it
	for _, st := range sf.Stmts {
		ld, ok := st.(*syntax.LoadStmt)
		if !ok {
			continue
		}
		if ld.ModuleName() != LibraryModule {
			return none, fmt.Errorf("the profile script loads %s, which the twin tool does not read", ld.ModuleName())
		}
		for i, id := range ld.From {
			todo = append(todo, id.Name)
			inScript.alias[ld.To[i].Name] = id.Name
			if p, ok := inLib.params[id.Name]; ok {
				inScript.params[ld.To[i].Name] = p
			}
		}
	}
	for n, d := range sdefs {
		inScript.params[n] = inScript.tableParam(d)
	}
	script := newReads(inScript)
	for _, st := range sf.Stmts {
		if _, ok := st.(*syntax.LoadStmt); !ok {
			script.scan(st, map[string][]string{})
		}
	}
	add(script)

	// the library functions reached
	seen := map[string]bool{}
	for len(todo) > 0 {
		n := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		d := ldefs[n]
		if d == nil || seen[n] {
			continue
		}
		seen[n] = true
		r := newReads(inLib)
		r.scan(d, map[string][]string{})
		add(r)
		for c := range r.names {
			todo = append(todo, c)
		}
	}
	if len(uses) > 0 {
		sort.Strings(uses)
		return none, fmt.Errorf("the profile script or the llama library code it reaches uses the CL table in a way the twin tool does not know (%s): it cannot tell which cluster settings are read there", strings.Join(uses, ", "))
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return none, fmt.Errorf("the profile script or the llama library code it reaches reads cl with a key that is not a string literal (%s): the twin tool cannot tell which cluster settings it uses", strings.Join(bad, ", "))
	}
	if script.plain > 0 && script.laid > 0 {
		return none, fmt.Errorf("the profile script uses its CL table both as it is and through cluster_settings, which lays engine_settings.llama over it: the twin tool cannot tell which values it runs on")
	}
	out := scriptUse{engine: script.laid > 0}
	for k := range keys {
		out.keys = append(out.keys, k)
	}
	sort.Strings(out.keys)
	return out, nil
}
