package script

import (
	"go.starlark.net/syntax"
)

// TextString is one string a script holds as data.
type TextString struct {
	Text string
	Line int
}

// Strings lists the string (and bytes) literals of src, unquoted, in the
// order they appear, docstrings and load() names too. Comments are not
// strings. It reads the syntax tree and runs nothing, so a string the script
// puts together ("a" + ".bin") is seen only in its parts.
func Strings(src string) ([]TextString, error) {
	f, err := fileOptions.Parse(mainFile, src, 0)
	if err != nil {
		return nil, syntaxError(err)
	}
	var out []TextString
	syntax.Walk(f, func(n syntax.Node) bool {
		if l, ok := n.(*syntax.Literal); ok && (l.Token == syntax.STRING || l.Token == syntax.BYTES) {
			if s, ok := l.Value.(string); ok {
				out = append(out, TextString{Text: s, Line: int(l.TokenPos.Line)})
			}
		}
		return true
	})
	return out, nil
}
