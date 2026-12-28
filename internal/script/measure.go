package script

import (
	"fmt"
	"regexp"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
)

// Measurements: what the scheduler measured about earlier launches, read
// back by a script with measured(key, node, engine), and the two plan()
// arguments that make it measure: measure_key and log_match. The scheduler
// keeps the rows (internal/measure); the runtime only asks the host.

// MeasureReader is implemented by a Host that has measurements. Measured
// returns the row of (key, node id, engine, digest) as a JSON object, or
// nil when there is none; digest is what a role of the engine build runs
// on the node (Engine.DigestFor). A Host without it answers every measured() with
// an empty dict.
type MeasureReader interface {
	Measured(key, node, engine, digest string) []byte
}

// Bounds of a plan's log filter.
const (
	MaxLogPatterns     = 16
	MaxLogPatternBytes = 256
)

// DefaultKeyPrefix starts the key of a plan without measure_key:
// "profile:<profile name>". A script's own key may not start with it.
const DefaultKeyPrefix = "profile:"

// measureKeyRE is the form of a measure key.
var measureKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/=+-]{0,199}$`)

// ReducerName is the top-level function a plan with log_match needs:
// on_ready(lines, need), defined in the script or loaded from a library.
const ReducerName = "on_ready"

func init() { predeclaredNames["measured"] = true }

// measured(key, node, engine) is the row as a frozen dict, {} when none.
func (r *run) measured(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var key string
	var nodeV starlark.Value
	var ev *engineValue
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "key", &key, "node", &nodeV, "engine", &ev); err != nil {
		return nil, invalidf("%v", err)
	}
	if !measureKeyRE.MatchString(key) {
		return nil, invalidf("measured: bad key %q (1 to 200 of A-Z a-z 0-9 . _ : / = + -, starting with a letter or digit)", key)
	}
	var node, platform string
	switch n := nodeV.(type) {
	case *nodeValue:
		node, platform = n.f.ID, n.f.Platform
	case starlark.String:
		nv, err := r.lookupNode("measured", string(n))
		if err != nil {
			return nil, err
		}
		node, platform = nv.f.ID, nv.f.Platform
	default:
		return nil, invalidf("measured: node must be a node or a node id or name, got %s", nodeV.Type())
	}
	digest := ev.e.DigestFor(platform)
	memo := strings.Join([]string{key, node, ev.e.Name, digest}, "\x00")
	if v, ok := r.measures[memo]; ok {
		return v, nil
	}
	var doc []byte
	if mr, ok := r.host.(MeasureReader); ok {
		doc = mr.Measured(key, node, ev.e.Name, digest)
	}
	var v starlark.Value = starlark.NewDict(0)
	if len(doc) > 0 {
		var err error
		if v, err = starlark.Call(thread, r.decode, starlark.Tuple{starlark.String(doc)}, nil); err != nil {
			return nil, fmt.Errorf("measured: the stored row is not JSON: %v", err)
		}
		if _, ok := v.(*starlark.Dict); !ok {
			return nil, fmt.Errorf("measured: the stored row is a %s, not a dict", v.Type())
		}
	}
	v.Freeze()
	if r.measures == nil {
		r.measures = map[string]starlark.Value{}
	}
	r.measures[memo] = v
	return v, nil
}

// planMeasure checks plan()'s log_match and measure_key and sets them on p.
func planMeasure(p *Plan, logMatch starlark.Value, key string) error {
	if key != "" {
		if !measureKeyRE.MatchString(key) {
			return invalidf("plan: bad measure_key %q (1 to 200 of A-Z a-z 0-9 . _ : / = + -, starting with a letter or digit)", key)
		}
		if strings.HasPrefix(key, DefaultKeyPrefix) {
			return invalidf("plan: measure_key %q starts with %q, which names a profile's own measurements; leave measure_key out for those", key, DefaultKeyPrefix)
		}
		p.MeasureKey = key
	}
	if logMatch == nil || logMatch == starlark.None {
		return nil
	}
	it, ok := logMatch.(starlark.Iterable)
	if !ok || logMatch.Type() == "string" || logMatch.Type() == "dict" {
		return invalidf("plan: log_match must be a list of patterns, got %s", logMatch.Type())
	}
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		s, ok := starlark.AsString(x)
		switch {
		case !ok:
			return invalidf("plan: log_match[%d] is a %s, not a string", i, x.Type())
		case i >= MaxLogPatterns:
			return invalidf("plan: log_match has more than %d patterns", MaxLogPatterns)
		case s == "" || len(s) > MaxLogPatternBytes:
			return invalidf("plan: log_match[%d] must be 1 to %d bytes, is %d", i, MaxLogPatternBytes, len(s))
		}
		if _, err := regexp.Compile(s); err != nil {
			return invalidf("plan: log_match[%d] %q is not an RE2 pattern: %v", i, s, err)
		}
		p.LogMatch = append(p.LogMatch, s)
	}
	return nil
}

// checkReducer says why a plan with log_match cannot be reduced ("" when
// it can): it needs a top-level on_ready(lines, need).
func checkReducer(p *Plan, globals starlark.StringDict) string {
	end, hasEnd := globals[EndReducerName]
	if hasEnd {
		fn, ok := end.(*starlark.Function)
		switch {
		case !ok:
			return fmt.Sprintf("plan: %s must be a function %s", EndReducerName, reducerShape(EndReducerName))
		case !reducerParams(EndReducerName, fn.NumParams()):
			return fmt.Sprintf("plan: %s must take three parameters (lines, need, info), takes %d", EndReducerName, fn.NumParams())
		case len(p.LogMatch) == 0:
			return fmt.Sprintf("plan: %s reads the log lines log_match keeps; give the plan a log_match", EndReducerName)
		}
		p.OnEnd = true
	}
	if len(p.LogMatch) == 0 {
		return ""
	}
	fn, ok := globals[ReducerName].(*starlark.Function)
	switch {
	case !ok:
		return fmt.Sprintf("plan: log_match needs a top-level %s in the script (define it, or load it from the library)", reducerShape(ReducerName))
	case !reducerParams(ReducerName, fn.NumParams()):
		return fmt.Sprintf("plan: %s must take two or three parameters (lines, need[, info]), takes %d", ReducerName, fn.NumParams())
	}
	return ""
}

// planReduceArgs sets p.ReduceArgs from plan(reduce_args=): a dict that
// json.encode accepts, at most MaxReduceArgBytes encoded.
func planReduceArgs(thread *starlark.Thread, p *Plan, v starlark.Value) error {
	if v == nil || v == starlark.None {
		return nil
	}
	d, ok := v.(*starlark.Dict)
	if !ok {
		return invalidf("plan: reduce_args must be a dict, got %s", v.Type())
	}
	enc, err := starlark.Call(thread, starlarkjson.Module.Members["encode"], starlark.Tuple{d}, nil)
	if err != nil {
		return invalidf("plan: reduce_args must be JSON-encodable: %v", err)
	}
	s := string(enc.(starlark.String))
	if len(s) > MaxReduceArgBytes {
		return invalidf("plan: reduce_args is %d bytes of JSON, more than %d", len(s), MaxReduceArgBytes)
	}
	p.ReduceArgs = s
	return nil
}

// CompileLogMatch compiles a plan's log_match (already checked by plan()).
func CompileLogMatch(pats []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(pats))
	for _, s := range pats {
		re, err := regexp.Compile(s)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}
