// Package llamalib runs functions of the llama engine package's script
// library (examples/engines/llama/lib/llama.star) from Go tests, in a bare
// Starlark thread with the script runtime's dialect: the differentials of
// fit_parse and projected_shares against internal/fitparams and the
// scheduler's share arithmetic use it. Tests only.
package llamalib

import (
	"bytes"
	"encoding/json"
	"flag"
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
	fn, ok := l.g[name]
	if !ok {
		return nil, fmt.Errorf("the library has no %s", name)
	}
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		v, err := ToStar(a)
		if err != nil {
			return nil, err
		}
		sargs[i] = v
	}
	v, err := starlark.Call(&starlark.Thread{Name: name}, fn, sargs, nil)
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

// ---- fit_parse against fitparams.Parse ----

// ProjectionM is a fitparams.Projection (or a value of the same JSON shape)
// as fit_parse returns it: every key present, ints int64.
func ProjectionM(p any) (M, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	figs := []string{"model_mib", "context_mib", "compute_mib", "output_mib", "self_mib", "scratch_mib"}
	entry := func(v any, extra map[string]any, draft bool) M {
		src, _ := v.(map[string]any)
		out := M{}
		for _, k := range figs {
			out[k] = num(src[k])
		}
		for k, def := range extra {
			if x, ok := src[k]; ok && x != nil {
				if _, isNum := def.(int64); isNum {
					out[k] = num(x)
				} else {
					out[k] = x
				}
			} else {
				out[k] = def
			}
		}
		if draft {
			out["draft"] = nil
			if d, ok := src["draft"].(map[string]any); ok {
				dm := M{}
				for _, k := range figs {
					dm[k] = num(d[k])
				}
				out["draft"] = dm
			}
		}
		return out
	}
	devs := []any{}
	if l, ok := raw["devices"].([]any); ok {
		for _, d := range l {
			devs = append(devs, entry(d, map[string]any{"name": "", "kind": "", "backend": ""}, true))
		}
	}
	out := M{
		"devices":       devs,
		"host":          entry(raw["host"], map[string]any{"resident_mib": int64(0), "lazy_mib": int64(0)}, true),
		"lazy_split":    raw["lazy_split"] == true,
		"build":         str(raw["build"]),
		"scratch_known": raw["scratch_known"] == true,
		"n_ctx":         num(raw["n_ctx"]),
		"flash_attn":    raw["flash_attn"] == true,
		"kv_quant":      raw["kv_quant"] == true,
	}
	return out, nil
}

func num(v any) int64 {
	if n, ok := v.(json.Number); ok {
		i, _ := n.Int64()
		return i
	}
	return 0
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// ParseCall is one fitparams.Parse call and its result.
type ParseCall struct {
	Stdout  string
	Devices []string
	Bytes   int64
	P       any // fitparams.Projection
	Err     error
}

// Calls collects calls of one kind, each distinct input once.
type Calls[T any] struct {
	mu    sync.Mutex
	seen  map[string]bool
	List  []T
	Total int
}

// Add records c under key unless the key was seen.
func (r *Calls[T]) Add(key string, c T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Total++
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	if r.seen[key] {
		return
	}
	r.seen[key] = true
	r.List = append(r.List, c)
}

// Snapshot is the calls so far.
func (r *Calls[T]) Snapshot() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]T(nil), r.List...)
}

// ParseKey is a Parse call's input as a key.
func ParseKey(stdout string, devices []string, bytes int64) string {
	return fmt.Sprintf("%q\x00%q\x00%d", stdout, devices, bytes)
}

// unreadable are the Go texts of a JSON form the decoder rejects.
var unreadable = []string{"the JSON output cannot be read", "the JSON output has more than one object"}

// CheckParse runs fit_parse on c's input and says how it differs from c's
// result ("" when it does not).
func (l *Lib) CheckParse(c ParseCall) string {
	goErr := ""
	if c.Err != nil {
		goErr = c.Err.Error()
	}
	var in any = c.Stdout
	if strings.HasPrefix(strings.TrimSpace(c.Stdout), "{") {
		v, err := DecodeJSON(c.Stdout)
		if err != nil {
			for _, u := range unreadable {
				if strings.HasPrefix(goErr, u) {
					return ""
				}
			}
			return fmt.Sprintf("the script runtime cannot decode it (%v), Go says %q", err, goErr)
		}
		in = v
	}
	r, err := l.Call("fit_parse", in, c.Devices, c.Bytes)
	if err != nil {
		return "fit_parse: " + err.Error()
	}
	t := r.([]any)
	libErr, _ := t[1].(string)
	switch {
	case goErr != "" || libErr != "":
		if goErr == libErr || strings.HasPrefix(goErr, unreadable[0]) && strings.HasPrefix(libErr, unreadable[0]) {
			return ""
		}
		return fmt.Sprintf("error: go %q, library %q", goErr, libErr)
	}
	want, err := ProjectionM(c.P)
	if err != nil {
		return err.Error()
	}
	return Diff(want, t[0])
}

// Floor fails (returns a text) when n is below least while the whole test
// set ran (no -run, -skip or -shuffle).
func Floor(what string, n, least int) string {
	for _, f := range []string{"test.run", "test.skip"} {
		if fl := flag.Lookup(f); fl != nil && fl.Value.String() != "" {
			return ""
		}
	}
	if n < least {
		return fmt.Sprintf("%s: %d distinct calls compared, want at least %d: the tests' input shrank", what, n, least)
	}
	return ""
}
