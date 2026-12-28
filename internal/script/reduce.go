package script

import (
	"context"
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
)

// Bounds of a reducer's result.
const (
	MaxReducedBytes = 16 << 10
	MaxWarnings     = 8
	MaxWarningBytes = 512
)

// Reduced is what a plan's on_ready made of its load log.
type Reduced struct {
	// JSON is the result dict, encoded (at most MaxReducedBytes).
	JSON []byte
	// Warnings are the strings of the result's "warnings" list, if any.
	Warnings []string
}

// Reduce runs src's on_ready(lines, need) once, as Run runs def plan: the
// same request (and so the same engine pins and libraries), host and
// limits, the top level of the script and its loads executed first. lines
// is the launch's filtered log, need the serving role's stated need. The
// result must be a dict that json.encode accepts; a "warnings" key, when
// present, must be a list of at most MaxWarnings strings. Every failure is
// an *Error.
func Reduce(ctx context.Context, src string, req Request, h Host, lim Limits, lines []string, need Need) (out Reduced, err error) {
	supervise.GuardRead("script.reduce", func() { out, err = reduce1(ctx, src, req, h, lim, lines, need) }, func(p any) {
		out, err = Reduced{}, &Error{Kind: KindInternal, Msg: fmt.Sprintf("script runtime panic: %v", p)}
	})
	return out, err
}

func reduce1(ctx context.Context, src string, req Request, h Host, lim Limits, lines []string, need Need) (Reduced, error) {
	if lim.MaxSteps == 0 {
		lim.MaxSteps = DefaultMaxSteps
	}
	if lim.Timeout <= 0 {
		lim.Timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, lim.Timeout)
	defer cancel()
	r := newRun(ctx, h)
	r.pins = req.Engines
	thread := &starlark.Thread{Name: "reduce", Print: func(*starlark.Thread, string) {}, Load: r.load}
	thread.SetMaxExecutionSteps(lim.MaxSteps)
	stop := context.AfterFunc(ctx, canceller{thread}.cancel)
	defer stop()
	classify := func(e error) error { return r.classify(ctx, thread, lim, e) }

	prog, entry, err := compileMain(src)
	if err != nil {
		return Reduced{}, err
	}
	globals, err := prog.Init(thread, r.predeclared)
	if err != nil {
		return Reduced{}, classify(err)
	}
	globals.Freeze()
	fn, ok := globals[ReducerName].(*starlark.Function)
	if !ok || fn.NumParams() != 2 {
		return Reduced{}, &Error{Kind: KindInvalid, Pos: entry.String(), Msg: fmt.Sprintf("the script has no top-level %s(lines, need)", ReducerName)}
	}
	ls := strList(lines)
	ls.Freeze()
	out, err := starlark.Call(thread, fn, starlark.Tuple{ls, newNeed(need)}, nil)
	if err != nil {
		return Reduced{}, classify(err)
	}
	if ctx.Err() != nil {
		return Reduced{}, classify(ctx.Err())
	}
	d, ok := out.(*starlark.Dict)
	if !ok {
		return Reduced{}, &Error{Kind: KindInvalid, Pos: entry.String(), Msg: fmt.Sprintf("%s must return a dict, got %s", ReducerName, out.Type())}
	}
	enc, err := starlark.Call(thread, starlarkjson.Module.Members["encode"], starlark.Tuple{d}, nil)
	if err != nil {
		return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s returned a dict json.encode refuses: %v", ReducerName, err)}
	}
	res := Reduced{JSON: []byte(string(enc.(starlark.String)))}
	if len(res.JSON) > MaxReducedBytes {
		return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s returned %d bytes of JSON, more than %d", ReducerName, len(res.JSON), MaxReducedBytes)}
	}
	if w, found, _ := d.Get(starlark.String("warnings")); found {
		list, ok := w.(*starlark.List)
		if !ok || list.Len() > MaxWarnings {
			return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s: warnings must be a list of at most %d strings", ReducerName, MaxWarnings)}
		}
		for i := 0; i < list.Len(); i++ {
			s, ok := starlark.AsString(list.Index(i))
			if !ok || len(s) > MaxWarningBytes {
				return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s: warnings[%d] must be a string of at most %d bytes", ReducerName, i, MaxWarningBytes)}
			}
			res.Warnings = append(res.Warnings, s)
		}
	}
	return res, nil
}
