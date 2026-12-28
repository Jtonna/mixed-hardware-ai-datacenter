package script

import (
	"context"
	"fmt"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/measure"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
)

// Bounds of a reducer's result, and of the plan's reduce_args.
const (
	MaxReducedBytes   = measure.MaxReducedBytes // what a row keeps
	MaxWarnings       = 8
	MaxWarningBytes   = 512
	MaxReduceArgBytes = 4 << 10
)

// EndReducerName is the optional reducer run when an instance ends, over
// the lines its serving role logged after ready.
const EndReducerName = "on_end"

// Reduced is what a plan's on_ready made of its load log.
type Reduced struct {
	// JSON is the result dict, encoded (at most MaxReducedBytes).
	JSON []byte
	// Warnings are the strings of the result's "warnings" list, if any.
	Warnings []string
	// Needs is the result's "needs" dict, if any: by role name, the need
	// the role should be reserved at now ({"device_mib": n, "ram_mib": n},
	// either left out: 0). The scheduler reads it from an on_end called
	// while the instance serves (ReduceInfo.Serving) and only raises a
	// role's reservation with it, never lowers it.
	Needs map[string]Need
}

// MaxNeedMiB bounds a figure of a reducer's needs.
const MaxNeedMiB = 1 << 24

// MaxNeedRoles bounds the roles of a reducer's needs.
const MaxNeedRoles = 64

// ReduceInfo is what a reducer is told beside its lines and need: its
// optional third parameter, info, a frozen dict
//
//	{"lines_dropped": n, "args": {...}, "prior": <the row as fleet.measured() gives it>,
//	 "roles": [{"name": ..., "node": ..., "addr": "host:port", "device_mib": n, "ram_mib": n}, ...],
//	 "serving": bool}
type ReduceInfo struct {
	// LinesDropped counts the matching lines not given: past the cap for
	// on_ready, the older ones that gave way for on_end.
	LinesDropped int
	// Args is the plan's reduce_args (a JSON object; empty: {}).
	Args []byte
	// Prior is {"reduced": ..., "reduced_end": ...} of the row as it was
	// (a JSON object; empty: both {}).
	Prior []byte
	// Roles are the plan's roles as launched: the address each role that
	// does not serve reported ("" for the serving role), so a reducer can
	// tell which node a log line about a peer is about, and the need each
	// is reserved at now.
	Roles []ReduceRole
	// Serving: on_end runs while the instance serves, over the lines so
	// far (the scheduler's periodic call, ServingNeeds), not at its end.
	Serving bool
}

// ReduceRole is one role in ReduceInfo.
type ReduceRole struct {
	Name, Node, Addr string
	Need             Need
}

// Reduce runs src's on_ready(lines, need) or on_ready(lines, need, info)
// once, as Run runs def plan: the same request (and so the same engine
// pins and libraries), host and limits, the top level of the script and
// its loads executed first. lines is the launch's filtered log, need the
// serving role's stated need, info what ReduceInfo says. The result must
// be a dict that json.encode accepts; a "warnings" key, when present, must
// be a list of at most MaxWarnings strings. Every failure is an *Error.
func Reduce(ctx context.Context, src string, req Request, h Host, lim Limits, lines []string, need Need, info ReduceInfo) (out Reduced, err error) {
	supervise.GuardRead("script.reduce", func() { out, err = reduce1(ctx, src, req, h, lim, ReducerName, lines, need, info) }, func(p any) {
		out, err = Reduced{}, &Error{Kind: KindInternal, Msg: fmt.Sprintf("script runtime panic: %v", p)}
	})
	return out, err
}

// ReduceEnd runs src's on_end(lines, need, info) once, as Reduce runs
// on_ready: lines are the serving role's matching lines logged after
// ready (the newest). The result is checked as on_ready's.
func ReduceEnd(ctx context.Context, src string, req Request, h Host, lim Limits, lines []string, need Need, info ReduceInfo) (out Reduced, err error) {
	supervise.GuardRead("script.reduce_end", func() { out, err = reduce1(ctx, src, req, h, lim, EndReducerName, lines, need, info) }, func(p any) {
		out, err = Reduced{}, &Error{Kind: KindInternal, Msg: fmt.Sprintf("script runtime panic: %v", p)}
	})
	return out, err
}

// infoValue is info as the reducer gets it.
func infoValue(thread *starlark.Thread, info ReduceInfo) (*starlark.Dict, error) {
	decode := func(b []byte, empty string) (starlark.Value, error) {
		if len(b) == 0 {
			b = []byte(empty)
		}
		return starlark.Call(thread, starlarkjson.Module.Members["decode"], starlark.Tuple{starlark.String(b)}, nil)
	}
	args, err := decode(info.Args, "{}")
	if err != nil {
		return nil, err
	}
	prior, err := decode(info.Prior, `{"reduced":{},"reduced_end":{}}`)
	if err != nil {
		return nil, err
	}
	roles := make([]starlark.Value, 0, len(info.Roles))
	for _, r := range info.Roles {
		rd := starlark.NewDict(5)
		_ = rd.SetKey(starlark.String("name"), starlark.String(r.Name))
		_ = rd.SetKey(starlark.String("node"), starlark.String(r.Node))
		_ = rd.SetKey(starlark.String("addr"), starlark.String(r.Addr))
		_ = rd.SetKey(starlark.String("device_mib"), starlark.MakeInt64(r.Need.DeviceMiB))
		_ = rd.SetKey(starlark.String("ram_mib"), starlark.MakeInt64(r.Need.RAMMiB))
		roles = append(roles, rd)
	}
	d := starlark.NewDict(5)
	_ = d.SetKey(starlark.String("lines_dropped"), starlark.MakeInt(info.LinesDropped))
	_ = d.SetKey(starlark.String("args"), args)
	_ = d.SetKey(starlark.String("prior"), prior)
	_ = d.SetKey(starlark.String("roles"), starlark.NewList(roles))
	_ = d.SetKey(starlark.String("serving"), starlark.Bool(info.Serving))
	d.Freeze()
	return d, nil
}

// reduce1 runs the reducer name with (lines, need) or (lines, need, info).
func reduce1(ctx context.Context, src string, req Request, h Host, lim Limits, name string, lines []string, need Need, info ReduceInfo) (Reduced, error) {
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
	fn, ok := globals[name].(*starlark.Function)
	if !ok || !reducerParams(name, fn.NumParams()) {
		return Reduced{}, &Error{Kind: KindInvalid, Pos: entry.String(), Msg: fmt.Sprintf("the script has no top-level %s", reducerShape(name))}
	}
	ls := strList(lines)
	ls.Freeze()
	call := starlark.Tuple{ls, newNeed(need)}
	if fn.NumParams() == 3 {
		d, err := infoValue(thread, info)
		if err != nil {
			return Reduced{}, &Error{Kind: KindInternal, Msg: fmt.Sprintf("%s: info is not JSON: %v", name, err)}
		}
		call = append(call, d)
	}
	out, err := starlark.Call(thread, fn, call, nil)
	if err != nil {
		return Reduced{}, classify(err)
	}
	if ctx.Err() != nil {
		return Reduced{}, classify(ctx.Err())
	}
	d, ok := out.(*starlark.Dict)
	if !ok {
		return Reduced{}, &Error{Kind: KindInvalid, Pos: entry.String(), Msg: fmt.Sprintf("%s must return a dict, got %s", name, out.Type())}
	}
	enc, err := starlark.Call(thread, starlarkjson.Module.Members["encode"], starlark.Tuple{d}, nil)
	if err != nil {
		return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s returned a dict json.encode refuses: %v", name, err)}
	}
	res := Reduced{JSON: []byte(string(enc.(starlark.String)))}
	if len(res.JSON) > MaxReducedBytes {
		return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s returned %d bytes of JSON, more than %d", name, len(res.JSON), MaxReducedBytes)}
	}
	if w, found, _ := d.Get(starlark.String("warnings")); found {
		list, ok := w.(*starlark.List)
		if !ok || list.Len() > MaxWarnings {
			return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s: warnings must be a list of at most %d strings", name, MaxWarnings)}
		}
		for i := 0; i < list.Len(); i++ {
			s, ok := starlark.AsString(list.Index(i))
			if !ok || len(s) > MaxWarningBytes {
				return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s: warnings[%d] must be a string of at most %d bytes", name, i, MaxWarningBytes)}
			}
			res.Warnings = append(res.Warnings, s)
		}
	}
	if v, found, _ := d.Get(starlark.String("needs")); found {
		needs, err := reducedNeeds(v)
		if err != nil {
			return Reduced{}, &Error{Kind: KindInvalid, Msg: fmt.Sprintf("%s: needs %v", name, err)}
		}
		res.Needs = needs
	}
	return res, nil
}

// reducedNeeds reads a result's needs: {role name: {"device_mib": n,
// "ram_mib": n}}.
func reducedNeeds(v starlark.Value) (map[string]Need, error) {
	d, ok := v.(*starlark.Dict)
	if !ok || d.Len() > MaxNeedRoles {
		return nil, fmt.Errorf("must be a dict of at most %d roles", MaxNeedRoles)
	}
	out := map[string]Need{}
	for _, it := range d.Items() {
		name, ok := starlark.AsString(it[0])
		if !ok || !roleNameRE.MatchString(name) {
			return nil, fmt.Errorf("has a key that is not a role name: %s", it[0])
		}
		nd, ok := it[1].(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("[%q] must be a dict, got %s", name, it[1].Type())
		}
		var n Need
		for _, f := range nd.Items() {
			k, _ := starlark.AsString(f[0])
			i, ok := f[1].(starlark.Int)
			x, exact := i.Int64()
			if !ok || !exact || x < 0 || x > MaxNeedMiB {
				return nil, fmt.Errorf("[%q][%s] must be an int from 0 to %d", name, f[0], MaxNeedMiB)
			}
			switch k {
			case "device_mib":
				n.DeviceMiB = x
			case "ram_mib":
				n.RAMMiB = x
			default:
				return nil, fmt.Errorf("[%q] has %s; only device_mib and ram_mib", name, f[0])
			}
		}
		out[name] = n
	}
	return out, nil
}

// reducerShape is a reducer's signature, for messages.
func reducerShape(name string) string {
	if name == EndReducerName {
		return name + "(lines, need, info)"
	}
	return name + "(lines, need) or " + name + "(lines, need, info)"
}

// reducerParams: on_ready takes two or three parameters, on_end three.
func reducerParams(name string, n int) bool {
	if name == EndReducerName {
		return n == 3
	}
	return n == 2 || n == 3
}
