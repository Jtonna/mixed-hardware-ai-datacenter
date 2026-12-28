package script

import (
	"fmt"
	"strings"

	"go.starlark.net/syntax"
)

// EngineMention is one place a profile script names an engine with a
// literal: a load of one of its library files, or a call of engine().
type EngineMention struct {
	Engine string
	Line   int
	// Call is the mention as written, for a person to find it:
	// load("@<engine>//<file>.star") or engine("<engine>"[, build="<build>"]).
	Call string
}

// EngineMentions lists the engines src names with literal arguments, in the
// order they appear: the module of every load("@<engine>//<file>.star") and
// every call engine("<name>", ...) whose name (positional or name=) is a
// string literal. It reads the syntax tree with the dialect Run uses, so a
// comment or a string that is only data is not a mention. What it cannot
// see is said at the engine store's removal (docs/engine-packages.md): a
// name the script computes (engine(N) with N a variable), and an engine
// that a library of another engine names; such a script meets the missing
// engine at run time, as the error "no engine".
func EngineMentions(src string) ([]EngineMention, error) {
	f, err := fileOptions.Parse(mainFile, src, 0)
	if err != nil {
		return nil, syntaxError(err)
	}
	var out []EngineMention
	syntax.Walk(f, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.LoadStmt:
			mod := n.ModuleName()
			if m := loadRE.FindStringSubmatch(mod); m != nil {
				out = append(out, EngineMention{Engine: m[1], Line: int(n.Load.Line), Call: fmt.Sprintf("load(%q)", mod)})
			}
		case *syntax.CallExpr:
			id, ok := n.Fn.(*syntax.Ident)
			if !ok || id.Name != "engine" {
				return true
			}
			name, build, ok := engineCallArgs(n.Args)
			if !ok {
				return true // a computed name: seen at run time only
			}
			call := fmt.Sprintf("engine(%q)", name)
			if build != "" {
				call = fmt.Sprintf("engine(%q, build=%q)", name, build)
			}
			out = append(out, EngineMention{Engine: name, Line: int(n.Lparen.Line), Call: call})
		}
		return true
	})
	return out, nil
}

// engineCallArgs reads engine(name, build?) when name is a string literal;
// build is "" when it is absent or not a literal.
func engineCallArgs(args []syntax.Expr) (name, build string, ok bool) {
	pos := 0
	for _, a := range args {
		if kw, isKw := a.(*syntax.BinaryExpr); isKw && kw.Op == syntax.EQ {
			k, _ := kw.X.(*syntax.Ident)
			v, lit := stringLit(kw.Y)
			switch {
			case k != nil && k.Name == "name":
				name, ok = v, lit
			case k != nil && k.Name == "build" && lit:
				build = v
			}
			continue
		}
		v, lit := stringLit(a)
		switch pos {
		case 0:
			name, ok = v, lit
		case 1:
			if lit {
				build = v
			}
		}
		pos++
	}
	return name, build, ok && strings.TrimSpace(name) != ""
}

func stringLit(e syntax.Expr) (string, bool) {
	l, ok := e.(*syntax.Literal)
	if !ok || l.Token != syntax.STRING {
		return "", false
	}
	s, ok := l.Value.(string)
	return s, ok
}
