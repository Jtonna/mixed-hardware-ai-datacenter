package script

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelpath"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/supervise"
	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// mainFile is the name the profile script carries in positions.
const mainFile = "profile.star"

// entryName is what the top-level `def plan` is renamed to before the file
// is resolved. Inside the script `plan` then always means the built-in, so
// `return plan(roles, api="chat")` inside `def plan(req, fleet)` works. A
// space cannot appear in an identifier, so no script can name it.
const entryName = "plan entry"

// fileOptions are the Starlark dialect options, chosen deliberately:
//   - Set: on. Starlark sets keep insertion order, so they stay deterministic.
//   - While: off. for over a range or a list is enough for plans; together
//     with the step limit it keeps every loop visibly bounded.
//   - Recursion: off (the default check stays on). Plans never need it, and
//     a runaway recursion is a clear error instead of a step-limit hit.
//   - TopLevelControl: on. A library may build a table at top level.
//   - GlobalReassign: off. A name is bound once per file.
var fileOptions = &syntax.FileOptions{
	Set:             true,
	While:           false,
	TopLevelControl: true,
	GlobalReassign:  false,
	Recursion:       false,
}

// loadRE is the only module form load accepts: @<engine>//<file>.star
var loadRE = regexp.MustCompile(`^@([a-z0-9][a-z0-9._-]{0,63})//([A-Za-z0-9_][A-Za-z0-9_.-]*\.star)$`)

// Run executes src's `def plan(req, fleet)` against h and returns the
// validated plan. Every failure is an *Error.
func Run(ctx context.Context, src string, req Request, h Host, lim Limits) (p Plan, err error) {
	// A panic (a runtime or host bug) is reported through supervise and
	// becomes a KindInternal error; it never reaches the caller.
	supervise.GuardRead("script.run", func() { p, err = run1(ctx, src, req, h, lim) }, func(r any) {
		p, err = Plan{}, &Error{Kind: KindInternal, Msg: fmt.Sprintf("script runtime panic: %v", r)}
	})
	return p, err
}

func run1(ctx context.Context, src string, req Request, h Host, lim Limits) (p Plan, err error) {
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
	r.settings = req.EngineSettings
	thread := &starlark.Thread{
		Name:  "profile",
		Print: func(*starlark.Thread, string) {}, // print is a no-op: no output anywhere
		Load:  r.load,
	}
	thread.SetMaxExecutionSteps(lim.MaxSteps)
	r.thread = thread
	// When ctx ends, cancel the thread: the interpreter checks between
	// steps. A blocked probe sees ctx itself.
	stop := context.AfterFunc(ctx, canceller{thread}.cancel)
	defer stop()

	classify := func(e error) error { return r.classify(ctx, thread, lim, e) }

	prog, entry, err := compileMain(src)
	if err != nil {
		return Plan{}, err
	}
	globals, err := prog.Init(thread, r.predeclared)
	if err != nil {
		return Plan{}, classify(err)
	}
	fn, ok := globals[entryName].(*starlark.Function)
	if !ok {
		return Plan{}, &Error{Kind: KindSyntax, Msg: "plan is not a function", Pos: entry.String()}
	}
	globals.Freeze()

	out, err := starlark.Call(thread, fn, starlark.Tuple{r.requestValue(req), r.fleet}, nil)
	if err != nil && len(r.pending) > 0 && ctx.Err() == nil {
		// a pending probe answered None, which the script may not handle:
		// the run is pending, and runs again once the probe has its answer
		return Plan{Pending: r.pending, Files: r.fileList()}, nil
	}
	if err != nil {
		return Plan{}, classify(err)
	}
	if ctx.Err() != nil { // cancelled after the last step
		return Plan{}, classify(ctx.Err())
	}
	pv, ok := out.(*planValue)
	if !ok {
		return Plan{}, &Error{Kind: KindInvalid, Pos: entry.String(),
			Msg: fmt.Sprintf("def plan must return the value of plan(...), got %s", out.Type())}
	}
	p = pv.p
	if msg := checkReducer(&p, globals); msg != "" { // measure.go
		return Plan{}, &Error{Kind: KindInvalid, Pos: entry.String(), Msg: msg}
	}
	p.Files, p.MainFile = r.fileList(), r.mainModel()
	p.Pending = r.pending
	for e := range r.settingsRead {
		p.SettingsRead = append(p.SettingsRead, e)
	}
	sort.Strings(p.SettingsRead)
	p.LinkRead = r.linkRead
	return p, nil
}

// canceller.cancel runs on its own goroutine when the run's context ends.
// It is one atomic compare-and-swap (starlark.Thread.Cancel) and cannot
// panic, so it needs no supervision.
type canceller struct{ t *starlark.Thread }

func (c canceller) cancel() { c.t.Cancel("timeout") }

// Check parses and resolves src for the profile editor: syntax, names, the
// `def plan(req, fleet)` entry and the form of every load. It does not
// resolve loads, so names a library would bind are not checked beyond the
// load statement itself.
func Check(src string) (err error) {
	supervise.GuardRead("script.check", func() { _, _, err = compileMain(src) }, func(r any) {
		err = &Error{Kind: KindInternal, Msg: fmt.Sprintf("script runtime panic: %v", r)}
	})
	return err
}

// compileMain parses the main script, renames its entry def, checks the
// loads, and compiles it.
func compileMain(src string) (*starlark.Program, syntax.Position, error) {
	f, err := fileOptions.Parse(mainFile, src, 0)
	if err != nil {
		return nil, syntax.Position{}, syntaxError(err)
	}
	var entry *syntax.DefStmt
	for _, st := range f.Stmts {
		switch st := st.(type) {
		case *syntax.DefStmt:
			if st.Name.Name == "plan" {
				entry = st
			}
		case *syntax.LoadStmt:
			mod := st.ModuleName()
			if !loadRE.MatchString(mod) {
				return nil, syntax.Position{}, &Error{Kind: KindSyntax, Pos: st.Load.String(),
					Msg: fmt.Sprintf("load %q: only @<engine>//<file>.star can be loaded", mod)}
			}
			for _, id := range st.To {
				if id.Name == "plan" {
					return nil, syntax.Position{}, &Error{Kind: KindSyntax, Pos: id.NamePos.String(),
						Msg: "the name plan is reserved for def plan(req, fleet) and the plan() built-in"}
				}
			}
		}
	}
	if entry == nil {
		return nil, syntax.Position{}, &Error{Kind: KindSyntax, Pos: mainFile + ":1:1",
			Msg: "the script has no top-level def plan(req, fleet)"}
	}
	if len(entry.Params) != 2 {
		return nil, syntax.Position{}, &Error{Kind: KindSyntax, Pos: entry.Def.String(),
			Msg: fmt.Sprintf("def plan takes exactly two parameters (req, fleet), has %d", len(entry.Params))}
	}
	entry.Name.Name = entryName
	prog, err := starlark.FileProgram(f, isPredeclared)
	if err != nil {
		return nil, syntax.Position{}, syntaxError(err)
	}
	if mod, ok := f.Module.(*resolve.Module); ok {
		for _, b := range mod.Globals {
			if b.First != nil && b.First.Name == "plan" {
				return nil, syntax.Position{}, &Error{Kind: KindSyntax, Pos: b.First.NamePos.String(),
					Msg: "the name plan is reserved for def plan(req, fleet) and the plan() built-in"}
			}
		}
	}
	return prog, entry.Def, nil
}

func syntaxError(err error) error {
	var se syntax.Error
	if errors.As(err, &se) {
		return &Error{Kind: KindSyntax, Msg: se.Msg, Pos: se.Pos.String()}
	}
	var el resolve.ErrorList
	if errors.As(err, &el) && len(el) > 0 {
		msgs := make([]string, len(el))
		for i, e := range el {
			msgs[i] = e.Pos.String() + ": " + e.Msg
		}
		return &Error{Kind: KindSyntax, Msg: el[0].Msg, Pos: el[0].Pos.String(), Backtrace: strings.Join(msgs, "\n")}
	}
	return &Error{Kind: KindSyntax, Msg: err.Error()}
}

// ---- errors raised by built-ins ----

type invalidError struct{ msg, missing string }

func (e *invalidError) Error() string { return e.msg }

func invalidf(format string, a ...any) error {
	return &invalidError{msg: fmt.Sprintf(format, a...)}
}

type failError struct{ msg string }

func (e *failError) Error() string { return e.msg }

type probeError struct{ msg string }

func (e *probeError) Error() string { return e.msg }

// notNowError: the script named a node that takes no new load now.
type notNowError struct{ node, msg string }

func (e *notNowError) Error() string { return e.msg }

// classify turns any error out of the interpreter into an *Error.
func (r *run) classify(ctx context.Context, thread *starlark.Thread, lim Limits, err error) error {
	var out *Error
	if errors.As(err, &out) {
		return out
	}
	e := &Error{Kind: KindScript, Msg: err.Error()}
	// The innermost EvalError carries the deepest stack (a load wraps the
	// library's own EvalError).
	var inner *starlark.EvalError
	for x := err; x != nil; x = errors.Unwrap(x) {
		if ee, ok := x.(*starlark.EvalError); ok {
			inner = ee
		}
	}
	if inner != nil {
		e.Backtrace = inner.Backtrace()
		for i := len(inner.CallStack) - 1; i >= 0; i-- {
			if pos := inner.CallStack[i].Pos; pos.IsValid() && pos.Filename() != "<builtin>" {
				e.Pos = pos.String()
				break
			}
		}
	}
	var fe *failError
	var ie *invalidError
	var pe *probeError
	var ne *notNowError
	switch {
	case ctx.Err() != nil:
		e.Kind = KindTimeout
		e.Msg = fmt.Sprintf("script did not finish within %s (%v)", lim.Timeout, ctx.Err())
	case thread.ExecutionSteps() >= lim.MaxSteps:
		e.Kind = KindSteps
		e.Msg = fmt.Sprintf("script hit the step limit (%d steps)", lim.MaxSteps)
	case errors.As(err, &fe):
		e.Kind = KindFail
		e.Msg = fe.msg
	case errors.As(err, &ie):
		e.Kind = KindInvalid
		e.Msg, e.Missing = ie.msg, ie.missing
	case errors.As(err, &pe):
		e.Kind = KindProbe
		e.Msg = pe.msg
	case errors.As(err, &ne):
		e.Kind = KindNotNow
		e.Msg, e.Node = ne.msg, ne.node
	}
	return e
}

// ---- loading ----

type loadEntry struct {
	globals starlark.StringDict
	err     error
}

// load resolves @<engine>//<file>.star against the build the profile pins
// for that engine (Request.Engines), else the engine's active build.
// Each module is executed once per run, on the run's thread (so its steps
// count against the same limit); a cycle is an error.
func (r *run) load(thread *starlark.Thread, module string) (starlark.StringDict, error) {
	if e, ok := r.loaded[module]; ok {
		if e == nil {
			return nil, fmt.Errorf("load cycle through %s", module)
		}
		return e.globals, e.err
	}
	m := loadRE.FindStringSubmatch(module)
	if m == nil {
		return nil, invalidf("only @<engine>//<file>.star can be loaded")
	}
	build, pinned, _ := r.buildOf(m[1], "") // no explicit build: never refused
	eng, ok := r.engines().Engine(m[1], build)
	switch {
	case !ok && pinned:
		return nil, invalidf("no build %q of engine %q (the build the profile's engines pin names)", build, m[1])
	case !ok:
		return nil, invalidf("no engine %q", m[1])
	}
	src, ok := eng.Lib[m[2]]
	if !ok {
		src, ok = eng.Lib["lib/"+m[2]]
	}
	if !ok {
		return nil, invalidf("engine %s build %s has no library file %s", eng.Name, eng.Build, m[2])
	}
	r.loaded[module] = nil // in progress
	f, err := fileOptions.Parse(module, src, 0)
	var prog *starlark.Program
	if err == nil {
		prog, err = starlark.FileProgram(f, isPredeclared)
	}
	if err != nil {
		err = syntaxError(err) // an *Error with the library's position
		r.loaded[module] = &loadEntry{err: err}
		return nil, err
	}
	g, err := prog.Init(thread, r.predeclared)
	g.Freeze()
	r.loaded[module] = &loadEntry{globals: g, err: err}
	return g, err
}

func (r *run) engines() Engines {
	if r.eng == nil {
		r.eng = r.host.Engines()
	}
	return r.eng
}

func (r *run) fileList() []string {
	out := make([]string, 0, len(r.files))
	for f := range r.files {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// mainModel is Plan.MainFile, from the sizes the run was given: it looks at
// no file.
func (r *run) mainModel() string {
	main, size := "", int64(0)
	for f, n := range r.files {
		f = path.Clean(f)
		if main == "" || modelpath.MainFirst(f, n, main, size) {
			main, size = f, n
		}
	}
	return main
}
