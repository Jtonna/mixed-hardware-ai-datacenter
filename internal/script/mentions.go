package script

import (
	"fmt"
	"strings"

	"go.starlark.net/syntax"
)

// EngineMention is one place a script names an engine: a load of one of
// its library files, or a call of engine().
type EngineMention struct {
	// Engine is the engine named; "" when Computed.
	Engine string
	Line   int
	// Call is the mention as written, for a person to find it:
	// load("@<engine>//<file>.star"), engine("<engine>"[, build="<build>"]),
	// or for a computed name the call's source text, engine(ROLE).
	Call string
	// Computed: an engine() call whose name is not a string literal (a
	// variable, a constant, an expression, or no name at all). Which
	// engine it names is known only when the script runs.
	Computed bool
}

// EngineMentions lists the engines src names, in the order they appear:
// the module of every load("@<engine>//<file>.star") and every call
// engine(...). A call whose name (positional or name=) is a string literal
// names that engine; any other call is Computed: engine(ROLE) with ROLE a
// module constant counts, since what it names is not known without running
// the script. It reads the syntax tree with the dialect Run uses, so a
// comment or a string that is only data is not a mention. Not seen: the
// built-in under another name (e = engine; e("x")); the engine store's
// removal says so (docs/engine-packages.md).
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
				out = append(out, EngineMention{Line: int(n.Lparen.Line), Call: callText(src, n), Computed: true})
				return true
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

// callText is the source text of call c when it is on one line (columns
// count runes), else "engine(...)".
func callText(src string, c *syntax.CallExpr) string {
	start, end := c.Fn.Span()
	_, end = c.Span()
	if start.Line != end.Line || start.Line < 1 {
		return "engine(...)"
	}
	lines := strings.Split(src, "\n")
	if int(start.Line) > len(lines) {
		return "engine(...)"
	}
	line := []rune(lines[start.Line-1])
	from, to := int(start.Col)-1, int(end.Col)-1
	if from < 0 || to > len(line) || from >= to {
		return "engine(...)"
	}
	return string(line[from:to])
}
