package script

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"
	"go.starlark.net/starlarkstruct"
)

// Placeholders the script can put in args and env values.
var placeholders = map[string]string{
	"PORT":       "{port}",
	"KEY":        "{key}",
	"KEYFILE":    "{keyfile}",
	"MODELS":     "{models}",
	"BIND":       "{bind}",
	"ENGINE_DIR": "{engine_dir}",
}

// predeclaredNames is every name the runtime predeclares (Check uses it
// without a host).
var predeclaredNames = func() map[string]bool {
	m := map[string]bool{"engine": true, "files": true, "mem": true, "probe": true, "role": true,
		"addr": true, "role_key": true, "plan": true, "fail": true, "engine_settings": true}
	for k := range placeholders {
		m[k] = true
	}
	return m
}()

func isPredeclared(name string) bool { return predeclaredNames[name] }

var (
	roleNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	toolRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// tokenRE finds placeholder-looking tokens in args and env values.
	tokenRE = regexp.MustCompile(`\{([a-z_]+)(?::([^{}]*))?\}`)
)

// run is the state of one Run.
type run struct {
	ctx          context.Context
	host         Host
	eng          Engines
	nodes        []*nodeValue
	fleet        starlark.Value
	predeclared  starlark.StringDict
	files        map[string]int64 // the plan's files, with their size in bytes
	loaded       map[string]*loadEntry
	probes       map[string]starlark.Value
	decode       starlark.Value
	pins         map[string]string         // Request.Engines
	settings     map[string]map[string]any // Request.EngineSettings
	settingsRead map[string]bool           // engines whose settings the run read
	linkRead     bool                      // the run read a node's link_mbs
	stats        int                       // files.stat calls so far
	thread       *starlark.Thread
	pending      []string                  // asynchronous probes without an answer yet (probeasync.go)
	measures     map[string]starlark.Value // measured() results of this run (measure.go)
}

func newRun(ctx context.Context, h Host) *run {
	r := &run{ctx: ctx, host: h, files: map[string]int64{}, loaded: map[string]*loadEntry{}, settingsRead: map[string]bool{},
		probes: map[string]starlark.Value{}, decode: starlarkjson.Module.Members["decode"]}
	for _, f := range h.Nodes() {
		r.nodes = append(r.nodes, newNode(f, &r.linkRead))
	}
	fleet := starlarkstruct.FromStringDict(starlark.String("fleet"), starlark.StringDict{
		"nodes": starlark.NewBuiltin("fleet.nodes", r.fleetNodes),
		"node":  starlark.NewBuiltin("fleet.node", r.fleetNode),
		// place and wait are on fleet, not globals, as measured is: an
		// older scheduler loads a stored script that names them
		"place": starlark.NewBuiltin("fleet.place", r.fleetPlace), // place.go
		"wait":  starlark.NewBuiltin("fleet.wait", wait),          // wait.go
		// on fleet, not a global, so a script can test for it
		// (hasattr(fleet, "measured")) and run on an older scheduler too
		"measured": starlark.NewBuiltin("fleet.measured", r.measured), // measure.go
		"local":    starlark.NewBuiltin("fleet.local", r.fleetLocal),
	})
	fleet.Freeze()
	r.fleet = fleet
	filesMod := &starlarkstruct.Module{Name: "files", Members: starlark.StringDict{
		"path": starlark.NewBuiltin("files.path", r.filesPath),
		"stat": starlark.NewBuiltin("files.stat", r.filesStat),
	}}
	filesMod.Freeze()
	r.predeclared = starlark.StringDict{
		"engine":          starlark.NewBuiltin("engine", r.engine),
		"files":           filesMod,
		"mem":             starlark.NewBuiltin("mem", mem),
		"probe":           starlark.NewBuiltin("probe", r.probe),
		"role":            starlark.NewBuiltin("role", r.role),
		"addr":            starlark.NewBuiltin("addr", addr),
		"role_key":        starlark.NewBuiltin("role_key", roleKey),
		"plan":            starlark.NewBuiltin("plan", r.plan),
		"fail":            starlark.NewBuiltin("fail", fail),
		"engine_settings": starlark.NewBuiltin("engine_settings", r.engineSettings),
	}
	for k, v := range placeholders {
		r.predeclared[k] = starlark.String(v)
	}
	r.predeclared.Freeze()
	return r
}

func (r *run) requestValue(req Request) starlark.Value {
	keys := make([]string, 0, len(req.Options))
	for k := range req.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	opts := starlark.NewDict(len(keys))
	for _, k := range keys {
		_ = opts.SetKey(starlark.String(k), starlark.String(req.Options[k]))
	}
	names := make([]string, 0, len(req.Engines))
	for k := range req.Engines {
		names = append(names, k)
	}
	sort.Strings(names)
	pins := starlark.NewDict(len(names))
	for _, k := range names {
		_ = pins.SetKey(starlark.String(k), starlark.String(req.Engines[k]))
	}
	v := starlarkstruct.FromStringDict(starlark.String("request"), starlark.StringDict{
		"profile": starlark.String(req.Profile),
		"model":   starlark.String(req.Model),
		"options": opts,
		"engines": pins,
	})
	v.Freeze()
	return v
}

// strOrList unpacks None, a string, or a list/tuple of strings.
func strOrList(name string, v starlark.Value) (map[string]bool, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	if s, ok := v.(starlark.String); ok {
		return map[string]bool{string(s): true}, nil
	}
	it, ok := v.(starlark.Iterable)
	if !ok {
		return nil, invalidf("fleet.nodes: %s must be a string or a list of strings, got %s", name, v.Type())
	}
	out := map[string]bool{}
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for iter.Next(&x) {
		s, ok := x.(starlark.String)
		if !ok {
			return nil, invalidf("fleet.nodes: %s must be a string or a list of strings, got an element of type %s", name, x.Type())
		}
		out[string(s)] = true
	}
	return out, nil
}

func canRun(e Engine, n *nodeValue) bool {
	if e.Runtime == "container" {
		return n.hasCap("container_launch")
	}
	return len(e.Platforms[n.f.Platform]) > 0
}

// fits is a hint for scripts; the scheduler makes the real fit check.
// evict: against the figures with Potluck's instance on the node unloaded
// (the IfEvicted ones), else against free now. A RAM figure of -1 (not
// known) is left to the scheduler, as its own check does.
func fits(need Need, n *nodeValue, evict bool) bool {
	dev, ram := n.f.FreeDeviceMiB, n.f.FreeRAMMiB
	if evict {
		dev, ram = n.f.FreeDeviceMiBIfEvicted, n.f.FreeRAMMiBIfEvicted
	}
	if n.f.SharedMemory {
		return need.DeviceMiB+need.RAMMiB <= dev
	}
	return need.DeviceMiB <= dev && (ram < 0 || need.RAMMiB <= ram)
}

func (r *run) fleetNodes(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var canRunV, tierV, platV, fitsV starlark.Value
	evict := true
	if err := starlark.UnpackArgs(b.Name(), args, kwargs,
		"can_run?", &canRunV, "tier?", &tierV, "platform?", &platV, "fits?", &fitsV, "evict?", &evict); err != nil {
		return nil, invalidf("%v", err)
	}
	var eng *engineValue
	if canRunV != nil && canRunV != starlark.None {
		e, ok := canRunV.(*engineValue)
		if !ok {
			return nil, invalidf("fleet.nodes: can_run must be an engine, got %s", canRunV.Type())
		}
		eng = e
	}
	var need *needValue
	if fitsV != nil && fitsV != starlark.None {
		n, ok := fitsV.(*needValue)
		if !ok {
			return nil, invalidf("fleet.nodes: fits must be mem(...), got %s", fitsV.Type())
		}
		need = n
	}
	tiers, err := strOrList("tier", tierV)
	if err != nil {
		return nil, err
	}
	plats, err := strOrList("platform", platV)
	if err != nil {
		return nil, err
	}
	var out []starlark.Value
	for _, n := range r.nodes {
		if n.f.NotNow != "" {
			continue // takes no new load now: fleet.node(name) says so
		}
		if n.f.NoAuto || n.f.Local {
			continue // no_auto_nodes and the scheduler's machine: only by name (fleet.node, fleet.local, a role's node)
		}
		if eng != nil && !canRun(eng.e, n) {
			continue
		}
		if tiers != nil && !tiers[n.f.Tier] {
			continue
		}
		if plats != nil && !plats[n.f.Platform] {
			continue
		}
		if need != nil && !fits(need.n, n, evict) {
			continue
		}
		out = append(out, n)
	}
	return starlark.NewList(out), nil
}

// lookupNode finds a node by id, else by name: first among the nodes that
// take new load now, then among the ones that do not (NodeFacts.NotNow),
// which end the run with a KindNotNow error instead of returning. "no
// node" is a name no node of the scheduler has.
func (r *run) lookupNode(fn, name string) (*nodeValue, error) {
	for _, n := range r.nodes {
		if n.f.ID == name {
			return r.usable(fn, name, n)
		}
	}
	var found *nodeValue
	for _, n := range r.nodes {
		if n.f.Name == name && n.f.NotNow == "" {
			if found != nil {
				return nil, invalidf("%s: node name %q is ambiguous (ids %s and %s); use the id", fn, name, found.f.ID, n.f.ID)
			}
			found = n
		}
	}
	if found != nil {
		return found, nil
	}
	// Only nodes that take no new load now have the name: never a refusal
	// for that (it passes), but the run ends not_now on the one to wait for:
	// one that is there over one that is away (a reinstalled machine beside
	// its old entry), and among equals the first by id.
	var there, away []*nodeValue
	for _, n := range r.nodes {
		if n.f.Name == name {
			if n.f.Away {
				away = append(away, n)
			} else {
				there = append(there, n)
			}
		}
	}
	pick := append(there, away...)
	if len(pick) == 0 {
		return nil, &invalidError{msg: fmt.Sprintf("%s: no node %q", fn, name), missing: name}
	}
	if len(there) > 1 || len(there) == 0 && len(away) > 1 {
		group := there
		if len(group) == 0 {
			group = away
		}
		first := group[0]
		for _, n := range group[1:] {
			if n.f.ID < first.f.ID {
				first = n
			}
		}
		pick = []*nodeValue{first}
	}
	return r.usable(fn, name, pick[0])
}

// usable returns n, or the KindNotNow error of a node that takes no new
// load now.
func (r *run) usable(fn, name string, n *nodeValue) (*nodeValue, error) {
	if n.f.NotNow == "" {
		return n, nil
	}
	return nil, &notNowError{node: n.f.ID, msg: fmt.Sprintf("%s: node %q takes no new load now: %s", fn, name, n.f.NotNow)}
}

func (r *run) fleetNode(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &name); err != nil {
		return nil, invalidf("%v", err)
	}
	return r.lookupNode(b.Name(), name)
}

// fleetLocal is the scheduler's own machine (NodeFacts.Local), None when the
// fleet facts have none.
func (r *run) fleetLocal(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 0); err != nil {
		return nil, invalidf("%v", err)
	}
	for _, n := range r.nodes {
		if n.f.Local {
			return n, nil
		}
	}
	return starlark.None, nil
}

func (r *run) engine(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var build starlark.Value
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "build?", &build); err != nil {
		return nil, invalidf("%v", err)
	}
	bs := ""
	if build != nil && build != starlark.None {
		s, ok := build.(starlark.String)
		if !ok {
			return nil, invalidf("engine: build must be a string or None, got %s", build.Type())
		}
		bs = string(s)
	}
	bs, pinned, err := r.buildOf(name, bs)
	if err != nil {
		return nil, err
	}
	e, ok := r.engines().Engine(name, bs)
	if !ok || e.Build == "" {
		switch {
		case pinned:
			return nil, invalidf("engine: no build %q of engine %q (the build the profile's engines pin names)", bs, name)
		case bs != "":
			return nil, invalidf("engine: no build %q of engine %q", bs, name)
		}
		return nil, invalidf("engine: no engine %q (or it has no active build)", name)
	}
	if e.Runtime != "program" && e.Runtime != "container" {
		return nil, invalidf("engine: %s build %s has unknown runtime %q", e.Name, e.Build, e.Runtime)
	}
	return newEngine(e), nil
}

// buildOf is the build of engine name a script gets: the profile's pin when
// it has one, else build ("" is the active build). pinned says the pin
// decided. An explicit build other than the pin is refused: a profile runs
// one build of each engine, the one its library also comes from.
func (r *run) buildOf(name, build string) (b string, pinned bool, err error) {
	pin, ok := r.pins[name]
	switch {
	case !ok:
		return build, false, nil
	case build == "" || build == pin:
		return pin, true, nil
	}
	return "", false, invalidf("engine: build %q of engine %q is not the build the profile pins (engines: %s: %s); a profile runs one build of each engine: drop build= or change the pin", build, name, name, pin)
}

// engineSettings is engine_settings(name): the configuration's settings for
// engine name (engine_settings: {<name>: {...}}) as a frozen dict in key
// order, empty when there are none. Values are strings, bools, ints and
// floats. The run notes the engine, so a change of its settings makes the
// plan run again (Plan.SettingsRead).
func (r *run) engineSettings(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &name); err != nil {
		return nil, invalidf("%v", err)
	}
	if name == "" {
		return nil, invalidf("engine_settings: no engine name")
	}
	r.settingsRead[name] = true
	kv := r.settings[name]
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	d := starlark.NewDict(len(keys))
	for _, k := range keys {
		var v starlark.Value
		switch x := kv[k].(type) {
		case string:
			v = starlark.String(x)
		case bool:
			v = starlark.Bool(x)
		case int64:
			v = starlark.MakeInt64(x)
		case int:
			v = starlark.MakeInt(x)
		case float64:
			v = starlark.Float(x)
		default:
			return nil, invalidf("engine_settings: %s: %s has a value of type %T", name, k, kv[k])
		}
		_ = d.SetKey(starlark.String(k), v)
	}
	d.Freeze()
	return d, nil
}

func (r *run) filesPath(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var rel string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &rel); err != nil {
		return nil, invalidf("%v", err)
	}
	size, err := r.catalogFile(rel)
	if err != nil {
		return nil, invalidf("files.path: %v", err)
	}
	return newFile(rel, size), nil
}

// filesStat is files.stat(rel): the catalog file's facts, or None when the
// catalog has no such file. Same name and path rules as files.path, but the
// file is not one the script named: it does not join the plan's files. At
// most MaxFileStats calls per run.
func (r *run) filesStat(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var rel string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &rel); err != nil {
		return nil, invalidf("%v", err)
	}
	if !goodFileName(rel) {
		return nil, invalidf("files.stat: bad file name %q", rel)
	}
	if r.stats++; r.stats > MaxFileStats {
		return nil, invalidf("files.stat: more than %d calls in one run", MaxFileStats)
	}
	size, ok := r.host.FileSize(rel)
	if !ok {
		return starlark.None, nil
	}
	return newStat(size), nil
}

func goodFileName(rel string) bool { return rel != "" && !strings.ContainsAny(rel, "{}\x00") }

// catalogFile checks rel against the catalog, records it as a plan file
// and gives its size in bytes. Its error names no builtin: the caller
// (files.path, role(files=), a {file:} placeholder) prefixes its own.
func (r *run) catalogFile(rel string) (int64, error) {
	if !goodFileName(rel) {
		return 0, invalidf("bad file name %q", rel)
	}
	size, ok := r.host.FileSize(rel)
	if !ok {
		return 0, invalidf("the catalog has no file %q", rel)
	}
	r.files[rel] = size
	return size, nil
}

func toInt64(fn, name string, v starlark.Value) (int64, error) {
	i, ok := v.(starlark.Int)
	if !ok {
		return 0, invalidf("%s: %s must be an int, got %s", fn, name, v.Type())
	}
	n, ok := i.Int64()
	if !ok {
		return 0, invalidf("%s: %s is out of range", fn, name)
	}
	return n, nil
}

func mem(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var dev, ram starlark.Value = starlark.MakeInt(0), starlark.MakeInt(0)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "device_mib?", &dev, "ram_mib?", &ram); err != nil {
		return nil, invalidf("%v", err)
	}
	d, err := toInt64("mem", "device_mib", dev)
	if err != nil {
		return nil, err
	}
	m, err := toInt64("mem", "ram_mib", ram)
	if err != nil {
		return nil, err
	}
	if d < 0 || m < 0 {
		return nil, invalidf("mem: needs must not be negative (device_mib=%d, ram_mib=%d)", d, m)
	}
	return newNeed(Need{DeviceMiB: d, RAMMiB: m}), nil
}

func (r *run) probe(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var ev *engineValue
	var tool string
	var argv starlark.Value = starlark.NewList(nil)
	var helpersV, waitV, memV starlark.Value = starlark.None, starlark.None, starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "engine", &ev, "tool", &tool, "args?", &argv,
		"helpers?", &helpersV, "wait?", &waitV, "memory_mib?", &memV); err != nil {
		return nil, invalidf("%v", err)
	}
	if !toolRE.MatchString(tool) {
		return nil, invalidf("probe: bad tool name %q", tool)
	}
	list, err := r.argList("probe", argv)
	if err != nil {
		return nil, err
	}
	o, err := r.probeOptions(helpersV, waitV, memV)
	if err != nil {
		return nil, err
	}
	if o.set {
		return r.probeAsync(ev, tool, list, o) // probeasync.go
	}
	key := probeKey(ev.e.Name, ev.e.Build, tool, list)
	if v, ok := r.probes[key]; ok {
		return v, nil
	}
	out, err := r.host.Probe(r.ctx, ev.e.Name, ev.e.Build, tool, list)
	if err != nil {
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, &probeError{msg: fmt.Sprintf("probe %s %s: %v", ev.e.Name, tool, err)}
	}
	v, err := r.decodeProbe(ev, tool, out)
	if err != nil {
		return nil, err
	}
	r.probes[key] = v
	return v, nil
}

// decodeProbe is a probe's stdout as a frozen Starlark value.
func (r *run) decodeProbe(ev *engineValue, tool string, out []byte) (starlark.Value, error) {
	if len(out) > MaxProbeOutput {
		return nil, &probeError{msg: fmt.Sprintf("probe %s %s: output is %d bytes, more than %d", ev.e.Name, tool, len(out), MaxProbeOutput)}
	}
	v, err := starlark.Call(r.thread, r.decode, starlark.Tuple{starlark.String(out)}, nil)
	if err != nil {
		return nil, &probeError{msg: fmt.Sprintf("probe %s %s: output is not JSON: %v", ev.e.Name, tool, err)}
	}
	v.Freeze()
	return v, nil
}

func probeKey(engine, build, tool string, args []string) string {
	return strings.Join(append([]string{engine, build, tool}, args...), "\x00")
}

// argString converts one args element or env value.
func (r *run) argString(fn string, v starlark.Value) (string, error) {
	switch v := v.(type) {
	case starlark.String:
		if strings.IndexByte(string(v), 0) >= 0 { // a command line or an environment cannot carry one
			return "", invalidf("%s holds a NUL byte", fn)
		}
		return string(v), nil
	case starlark.Int:
		return v.String(), nil
	case *fileValue:
		return v.token(), nil
	}
	return "", invalidf("%s: want a string, int or file, got %s", fn, v.Type())
}

func (r *run) argList(fn string, v starlark.Value) ([]string, error) {
	it, ok := v.(starlark.Iterable)
	if !ok || v.Type() == "string" || v.Type() == "dict" {
		return nil, invalidf("%s: args must be a list, got %s", fn, v.Type())
	}
	out := []string{}
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		s, err := r.argString(fmt.Sprintf("%s: args[%d]", fn, i), x)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (r *run) role(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var nodeV starlark.Value
	var ev *engineValue
	var progV starlark.Value = starlark.None
	var argv starlark.Value = starlark.NewList(nil)
	var envV starlark.Value = starlark.NewDict(0)
	var needsV starlark.Value = newNeed(Need{})
	name := "main"
	serves := false
	var shmV starlark.Value = starlark.None
	health := ""
	var filesV, timeoutV starlark.Value = starlark.None, starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "node", &nodeV, "engine", &ev, "program?", &progV,
		"args?", &argv, "env?", &envV, "needs?", &needsV, "name?", &name, "serves?", &serves, "shm_mib?", &shmV, "health?", &health,
		"files?", &filesV, "ready_timeout_s?", &timeoutV); err != nil {
		return nil, invalidf("%v", err)
	}
	var n *nodeValue
	switch v := nodeV.(type) {
	case *nodeValue:
		n = v
	case starlark.String:
		var err error
		if n, err = r.lookupNode("role", string(v)); err != nil {
			return nil, err
		}
	default:
		return nil, invalidf("role: node must be a node or a node name, got %s", nodeV.Type())
	}
	if !roleNameRE.MatchString(name) {
		return nil, invalidf("role: bad role name %q", name)
	}
	needs, ok := needsV.(*needValue)
	if !ok {
		return nil, invalidf("role %s: needs must be mem(...), got %s", name, needsV.Type())
	}
	e := ev.e
	ro := Role{Name: name, Node: n.f.ID, Engine: e.Name, Build: e.Build, Runtime: e.Runtime, Needs: needs.n, Serves: serves,
		Digest: e.DigestFor(n.f.Platform)}
	if health != "" && (!strings.HasPrefix(health, "/") || strings.ContainsAny(health, " \t\r\n#")) {
		return nil, invalidf("role %s: health must be a path starting with /, got %q", name, health)
	}
	ro.Health = health
	switch e.Runtime {
	case "program":
		files := e.Platforms[n.f.Platform]
		if len(files) == 0 {
			return nil, invalidf("role %s: engine %s build %s has no files for platform %q of node %s", name, e.Name, e.Build, n.f.Platform, n.f.ID)
		}
		prog, ok := progV.(starlark.String)
		if !ok {
			return nil, invalidf("role %s: engine %s is a program engine; program must be a string, got %s", name, e.Name, progV.Type())
		}
		found := false
		for _, f := range files {
			if f == string(prog) {
				found = true
				break
			}
		}
		if !found {
			return nil, invalidf("role %s: engine %s build %s has no program %q for platform %q", name, e.Name, e.Build, string(prog), n.f.Platform)
		}
		ro.Program = string(prog)
	case "container":
		if progV != starlark.None {
			return nil, invalidf("role %s: engine %s is a container engine; leave program out", name, e.Name)
		}
		if !n.hasCap("container_launch") {
			return nil, invalidf("role %s: node %s cannot launch containers (no container_launch capability)", name, n.f.ID)
		}
		if e.Image == "" {
			return nil, invalidf("role %s: container engine %s build %s has no image", name, e.Name, e.Build)
		}
		ro.Image = e.Image
	}
	if shmV != starlark.None {
		iv, ok := shmV.(starlark.Int)
		if !ok {
			return nil, invalidf("role %s: shm_mib must be an int, got %s", name, shmV.Type())
		}
		shm, ok := iv.Int64()
		if !ok || shm < 0 {
			return nil, invalidf("role %s: shm_mib must not be negative", name)
		}
		if shm > 0 && e.Runtime != "container" {
			return nil, invalidf("role %s: shm_mib is for container engines only; engine %s is a %s engine", name, e.Name, e.Runtime)
		}
		ro.ShmMiB = shm
	}
	var err error
	if ro.Files, err = r.roleFiles(name, filesV); err != nil {
		return nil, err
	}
	if timeoutV != starlark.None {
		t, err := toInt64("role "+name, "ready_timeout_s", timeoutV)
		if err != nil {
			return nil, err
		}
		if t <= 0 || t > maxReadyTimeoutS {
			return nil, invalidf("role %s: ready_timeout_s must be between 1 and %d, got %d", name, maxReadyTimeoutS, t)
		}
		ro.ReadyTimeoutS = int(t)
	}
	if ro.Args, err = r.argList("role "+name, argv); err != nil {
		return nil, err
	}
	for i, a := range ro.Args {
		for _, m := range tokenRE.FindAllStringSubmatch(a, -1) {
			if m[1] != "key" {
				continue
			}
			if m[2] != "" || strings.Contains(m[0], ":") {
				return nil, invalidf("role %s: args[%d] holds role_key(%q): a key on a command line can be read by other users of the node; pass it in env (env = {\"PEER_KEY\": role_key(%q)})", name, i, m[2], m[2])
			}
			return nil, invalidf("role %s: args[%d] holds KEY: a key on a command line can be read by other users of the node; pass it in env (env = {\"API_KEY\": KEY}) or as a file (KEYFILE)", name, i)
		}
	}
	env, ok := envV.(*starlark.Dict)
	if !ok {
		return nil, invalidf("role %s: env must be a dict, got %s", name, envV.Type())
	}
	ro.Env = map[string]string{}
	for _, kv := range env.Items() {
		k, ok := kv[0].(starlark.String)
		if !ok || k == "" || strings.ContainsAny(string(k), "=\x00") {
			return nil, invalidf("role %s: bad env name %s", name, kv[0].String())
		}
		s, err := r.argString(fmt.Sprintf("role %s: env[%s]", name, k), kv[1])
		if err != nil {
			return nil, err
		}
		ro.Env[string(k)] = s
	}
	for _, s := range append(append([]string{}, ro.Args...), mapValues(ro.Env)...) {
		if err := r.checkTokens(name, s); err != nil {
			return nil, err
		}
	}
	return newRole(ro), nil
}

// maxReadyTimeoutS bounds ready_timeout_s, of a plan and of a role: the
// longest whole-second wait the scheduler can hold (a time.Duration, about
// 292 years). The Go path's load timeout (instance.LoadTimeoutFor) has no
// bound of its own, so a script that ports it (the llama library's
// load_timeout_s) must be able to return any value it gives; a bound of a
// day refused a slow link's plan that kind llama would wait for.
const maxReadyTimeoutS = math.MaxInt64 / int64(time.Second)

// roleFiles is role(files=...): None keeps the plan's files (nil); a list
// of files.path() values or catalog paths is this role's own list, sorted
// and without repeats ([] for none). Each file counts as one the script
// named, so it is also in the plan's files.
func (r *run) roleFiles(name string, v starlark.Value) ([]string, error) {
	if v == starlark.None {
		return nil, nil
	}
	it, ok := v.(starlark.Iterable)
	if !ok || v.Type() == "string" || v.Type() == "dict" {
		return nil, invalidf("role %s: files must be a list of files (files.path) or catalog paths, got %s", name, v.Type())
	}
	out := []string{}
	seen := map[string]bool{}
	iter := it.Iterate()
	defer iter.Done()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		var rel string
		switch f := x.(type) {
		case *fileValue:
			rel = f.rel
		case starlark.String:
			rel = string(f)
			if _, err := r.catalogFile(rel); err != nil {
				return nil, invalidf("role %s: files[%d]: %v", name, i, err)
			}
		default:
			return nil, invalidf("role %s: files[%d] is a %s, not a file (files.path) or a catalog path", name, i, x.Type())
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out, nil
}

func mapValues(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// checkTokens refuses a placeholder the agent would refuse, and records a
// {file:<rel>} written by hand as a used catalog file. {addr:<role>} is
// checked by plan(), which knows the roles.
func (r *run) checkTokens(role, s string) error {
	for _, m := range tokenRE.FindAllStringSubmatch(s, -1) {
		switch m[1] {
		case "key":
			// {key:<role>} is another role's key (role_key), checked by plan()
			if strings.Contains(m[0], ":") && !roleNameRE.MatchString(m[2]) {
				return invalidf("role %s: bad placeholder %s", role, m[0])
			}
		case "port", "keyfile", "models", "bind", "engine_dir":
			if strings.Contains(m[0], ":") {
				return invalidf("role %s: bad placeholder %s", role, m[0])
			}
		case "file":
			if _, err := r.catalogFile(m[2]); err != nil {
				return invalidf("role %s: %s: %v", role, m[0], err)
			}
		case "addr":
		default:
			return invalidf("role %s: unknown placeholder %s", role, m[0])
		}
	}
	return nil
}

func addr(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &name); err != nil {
		return nil, invalidf("%v", err)
	}
	if !roleNameRE.MatchString(name) {
		return nil, invalidf("addr: bad role name %q", name)
	}
	return starlark.String("{addr:" + name + "}"), nil
}

// roleKey is the token for another role's per-launch key, which the
// scheduler fills in (only in the serving role's env) before it sends the
// serving role's launch.
func roleKey(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &name); err != nil {
		return nil, invalidf("%v", err)
	}
	if !roleNameRE.MatchString(name) {
		return nil, invalidf("role_key: bad role name %q", name)
	}
	return starlark.String("{key:" + name + "}"), nil
}

func fail(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &msg); err != nil {
		return nil, invalidf("%v", err)
	}
	return nil, &failError{msg: msg}
}

func (r *run) plan(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var rolesV starlark.Value
	var api string
	health, keep := "/health", "on_demand"
	var timeout starlark.Value = starlark.MakeInt(600)
	var defaultsV, usageV starlark.Value = starlark.None, starlark.None
	var logMatch starlark.Value
	var measureKey string
	var reduceArgs starlark.Value
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "roles", &rolesV, "api", &api,
		"health?", &health, "keep?", &keep, "ready_timeout_s?", &timeout,
		"request_defaults?", &defaultsV, "usage?", &usageV,
		"log_match?", &logMatch, "measure_key?", &measureKey, "reduce_args?", &reduceArgs); err != nil {
		return nil, invalidf("%v", err)
	}
	it, ok := rolesV.(starlark.Iterable)
	if !ok || rolesV.Type() == "string" || rolesV.Type() == "dict" {
		return nil, invalidf("plan: roles must be a list of roles, got %s", rolesV.Type())
	}
	p := Plan{API: api, Health: health, Keep: keep}
	names := map[string]bool{}
	iter := it.Iterate()
	var x starlark.Value
	for i := 0; iter.Next(&x); i++ {
		rv, ok := x.(*roleValue)
		if !ok {
			iter.Done()
			return nil, invalidf("plan: roles[%d] is a %s, not a role", i, x.Type())
		}
		if names[rv.r.Name] {
			iter.Done()
			return nil, invalidf("plan: two roles are named %q; give each role its own name=", rv.r.Name)
		}
		names[rv.r.Name] = true
		ro := rv.r
		ro.Args = append([]string{}, ro.Args...)
		env := make(map[string]string, len(ro.Env))
		for k, v := range ro.Env {
			env[k] = v
		}
		ro.Env = env
		if ro.Files != nil {
			ro.Files = append([]string{}, ro.Files...)
		}
		p.Roles = append(p.Roles, ro)
	}
	iter.Done()
	if len(p.Roles) == 0 {
		return nil, invalidf("plan: no roles")
	}
	switch api {
	case "chat", "images", "audio":
	default:
		return nil, invalidf("plan: api must be chat, images or audio, got %q", api)
	}
	switch keep {
	case "on_demand", "always":
	default:
		return nil, invalidf("plan: keep must be on_demand or always, got %q", keep)
	}
	if !strings.HasPrefix(health, "/") || strings.ContainsAny(health, " \t\r\n#") {
		return nil, invalidf("plan: health must be a path starting with /, got %q", health)
	}
	t, err := toInt64("plan", "ready_timeout_s", timeout)
	if err != nil {
		return nil, err
	}
	if t <= 0 || t > maxReadyTimeoutS {
		return nil, invalidf("plan: ready_timeout_s must be between 1 and %d, got %d", maxReadyTimeoutS, t)
	}
	p.ReadyTimeoutS = int(t)
	if p.RequestDefaults, p.Usage, err = wireOptions(api, defaultsV, usageV); err != nil {
		return nil, err
	}
	if err := planMeasure(&p, logMatch, measureKey); err != nil { // measure.go
		return nil, err
	}
	if err := planReduceArgs(thread, &p, reduceArgs); err != nil { // measure.go
		return nil, err
	}

	serving := 0
	for _, ro := range p.Roles {
		if ro.Serves {
			serving++
		}
	}
	switch {
	case serving == 0 && len(p.Roles) == 1:
		p.Roles[0].Serves = true
	case serving == 0:
		return nil, invalidf("plan: %d roles and none has serves=True; exactly one must serve", len(p.Roles))
	case serving > 1:
		return nil, invalidf("plan: %d roles have serves=True; exactly one must serve", serving)
	}
	for _, ro := range p.Roles {
		if ro.Needs.DeviceMiB < 0 || ro.Needs.RAMMiB < 0 {
			return nil, invalidf("plan: role %s has a negative need", ro.Name)
		}
		vals := append(append([]string{}, ro.Args...), mapValues(ro.Env)...)
		for _, s := range vals {
			for _, m := range tokenRE.FindAllStringSubmatch(s, -1) {
				if m[1] != "addr" && (m[1] != "key" || m[2] == "") {
					continue
				}
				switch {
				case !names[m[2]]:
					return nil, invalidf("plan: role %s uses %s but the plan has no role %q", ro.Name, m[0], m[2])
				case m[2] == ro.Name && m[1] == "addr":
					return nil, invalidf("plan: role %s uses its own address %s; use BIND and PORT", ro.Name, m[0])
				case m[2] == ro.Name:
					return nil, invalidf("plan: role %s uses its own key %s; use KEY or KEYFILE", ro.Name, m[0])
				case m[1] == "key" && !ro.Serves:
					return nil, invalidf("plan: role %s uses %s but does not serve; only the serving role may hold another role's key", ro.Name, m[0])
				}
			}
		}
	}
	return &planValue{p: p}, nil
}
