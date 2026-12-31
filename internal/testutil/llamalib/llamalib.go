// Package llamalib runs functions of the llama engine package's script
// library (examples/engines/llama/lib/llama.star) from Go tests, in a bare
// Starlark thread with the script runtime's dialect. Tests only.
package llamalib

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
	"go.starlark.net/syntax"
)

// dialect is the script runtime's (internal/script runtime.go fileOptions).
var dialect = &syntax.FileOptions{Set: true, While: false, TopLevelControl: true, GlobalReassign: false, Recursion: false}

// Lib is the library's globals, loaded once.
type Lib struct {
	g  starlark.StringDict
	mu sync.Mutex
}

var (
	once   sync.Once
	loaded *Lib
	errLib error
)

// Path is the library file, from this source file's place in the module.
func Path() string {
	_, self, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(self), "..", "..", "..", "examples", "engines", "llama", "lib", "llama.star")
}

// Load loads the library (once per process).
func Load() (*Lib, error) {
	once.Do(func() {
		src, err := os.ReadFile(Path())
		if err != nil {
			errLib = err
			return
		}
		unused := func(name string) *starlark.Builtin {
			return starlark.NewBuiltin(name, func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
				return nil, fmt.Errorf("%s is not available here", name)
			})
		}
		pre := starlark.StringDict{
			"BIND": starlark.String("{bind}"), "PORT": starlark.String("{port}"), "KEYFILE": starlark.String("{keyfile}"),
			"MODELS": starlark.String("{models}"), "KEY": starlark.String("{key}"), "ENGINE_DIR": starlark.String("{engine_dir}"),
		}
		for _, n := range []string{"fail", "role", "addr", "mem", "engine", "probe", "plan", "role_key", "files", "engine_settings"} {
			pre[n] = unused(n)
		}
		th := &starlark.Thread{Name: "llamalib"}
		g, err := starlark.ExecFileOptions(dialect, th, "@llama//llama.star", src, pre)
		if err != nil {
			errLib = err
			return
		}
		g.Freeze()
		loaded = &Lib{g: g}
	})
	return loaded, errLib
}

// Call calls a library function with Go arguments (ToStar) and returns its
// result as Go values (FromStar).
func (l *Lib) Call(name string, args ...any) (any, error) {
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		v, err := ToStar(a)
		if err != nil {
			return nil, err
		}
		sargs[i] = v
	}
	v, err := CallStar(&starlark.Thread{Name: name}, l.g, name, sargs)
	if err != nil {
		return nil, err
	}
	return FromStar(v), nil
}

// DecodeJSON is the script runtime's decode of a probe's stdout
// (starlarkjson.decode), as a Starlark value for Call (Raw).
func DecodeJSON(s string) (Raw, error) {
	v, err := starlark.Call(&starlark.Thread{Name: "decode"}, starlarkjson.Module.Members["decode"], starlark.Tuple{starlark.String(s)}, nil)
	if err != nil {
		return Raw{}, err
	}
	v.Freeze()
	return Raw{v}, nil
}

// Raw is a Starlark value passed to Call as is.
type Raw struct{ V starlark.Value }

// M is a dict whose keys are written in sorted order.
type M map[string]any

// ToStar converts nil, bool, ints, float64, string, []string, []int,
// []any, M and Raw.
func ToStar(v any) (starlark.Value, error) {
	switch x := v.(type) {
	case nil:
		return starlark.None, nil
	case Raw:
		return x.V, nil
	case bool:
		return starlark.Bool(x), nil
	case int:
		return starlark.MakeInt(x), nil
	case int64:
		return starlark.MakeInt64(x), nil
	case float64:
		return starlark.Float(x), nil
	case string:
		return starlark.String(x), nil
	case []string:
		l := make([]starlark.Value, len(x))
		for i, s := range x {
			l[i] = starlark.String(s)
		}
		return starlark.NewList(l), nil
	case []int:
		l := make([]starlark.Value, len(x))
		for i, n := range x {
			l[i] = starlark.MakeInt(n)
		}
		return starlark.NewList(l), nil
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			s, err := ToStar(e)
			if err != nil {
				return nil, err
			}
			l[i] = s
		}
		return starlark.NewList(l), nil
	case M:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := starlark.NewDict(len(x))
		for _, k := range keys {
			s, err := ToStar(x[k])
			if err != nil {
				return nil, err
			}
			_ = d.SetKey(starlark.String(k), s)
		}
		return d, nil
	}
	return nil, fmt.Errorf("llamalib: cannot pass a %T", v)
}

// FromStar converts a result: None is nil, ints int64, lists and tuples
// []any, dicts M.
func FromStar(v starlark.Value) any {
	switch x := v.(type) {
	case starlark.NoneType:
		return nil
	case starlark.Bool:
		return bool(x)
	case starlark.Int:
		n, _ := x.Int64()
		return n
	case starlark.Float:
		return float64(x)
	case starlark.String:
		return string(x)
	case *starlark.List:
		out := make([]any, x.Len())
		for i := range out {
			out[i] = FromStar(x.Index(i))
		}
		return out
	case starlark.Tuple:
		out := make([]any, len(x))
		for i := range out {
			out[i] = FromStar(x[i])
		}
		return out
	case *starlark.Dict:
		out := M{}
		for _, it := range x.Items() {
			k, _ := starlark.AsString(it[0])
			out[k] = FromStar(it[1])
		}
		return out
	}
	return fmt.Sprintf("<%s>", v.Type())
}

// Diff lists where got differs from want ("" when equal), with paths.
func Diff(want, got any) string {
	var out []string
	diff("", want, got, &out)
	if len(out) > 8 {
		out = append(out[:8], fmt.Sprintf("... %d more", len(out)-8))
	}
	return strings.Join(out, "; ")
}

func diff(path string, want, got any, out *[]string) {
	switch w := want.(type) {
	case M:
		g, ok := got.(M)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: want a dict, got %v", path, got))
			return
		}
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			diff(path+"."+k, w[k], g[k], out)
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			*out = append(*out, fmt.Sprintf("%s: want %v, got %v", path, want, got))
			return
		}
		for i := range w {
			diff(fmt.Sprintf("%s[%d]", path, i), w[i], g[i], out)
		}
	default:
		if fmt.Sprint(want) != fmt.Sprint(got) || fmt.Sprintf("%T", want) != fmt.Sprintf("%T", got) {
			*out = append(*out, fmt.Sprintf("%s: want %v (%T), got %v (%T)", path, want, want, got, got))
		}
	}
}
