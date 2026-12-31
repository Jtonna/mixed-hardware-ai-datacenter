package config

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// Profiles of kind script (engine-agnostic profiles). The profile carries a
// Starlark script that decides at load time which engine builds run where;
// the scheduler checks the plan's memory needs and launches it through the
// agents. A write is refused when the script does not parse or resolve
// (script.Check). Scripts are written with the same permission as any
// profile edit (settings): the runtime bounds a run by steps and wall clock
// but has no memory cap of its own, so only trusted people may write them.

// MaxScriptBytes is the largest profile script accepted.
const MaxScriptBytes = 256 << 10

// scriptOptions turns a profile's options (a map of scalars as written) into
// the strings req.options presents. nil options give nil.
func scriptOptions(v any) (map[string]string, error) {
	if v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("must be a map of names to strings, numbers or booleans")
	}
	out := make(map[string]string, len(m))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch x := m[k].(type) {
		case string:
			out[k] = x
		case bool:
			out[k] = strconv.FormatBool(x)
		case int:
			out[k] = strconv.Itoa(x)
		case int64:
			out[k] = strconv.FormatInt(x, 10)
		case float64:
			out[k] = strconv.FormatFloat(x, 'f', -1, 64)
		case uint64:
			out[k] = strconv.FormatUint(x, 10)
		default:
			return nil, fmt.Errorf("%q: must be a string, a number or a boolean", k)
		}
	}
	return out, nil
}

// validateScript checks a kind: script profile.
func validateScript(p *core.Profile, r *ProfileSpec, pf func(field, format string, a ...any)) {
	switch {
	case r.Script == "":
		pf("script", "is required for kind: script")
	case len(r.Script) > MaxScriptBytes:
		pf("script", "is %d bytes; at most %d", len(r.Script), MaxScriptBytes)
	default:
		if err := script.Check(r.Script); err != nil {
			pf("script", "%v", err)
		}
	}
	if _, err := scriptOptions(r.Options); err != nil {
		pf("options", "%v", err)
	}
	validateEnginePins(r.Engines, pf)
	if r.Engine != "" {
		pf("engine", "is not used by kind: script (the script names its engines)")
	}
	notHere := []struct {
		field string
		set   bool
	}{
		{"model", r.Model != ""}, {"ctx", r.Ctx != nil}, {"parallel", r.Parallel != nil},
		{"kv_quant", r.KVQuant != ""}, {"flash_attn", r.FlashAttn != nil},
		{"allow_tiers", r.AllowTiers != nil}, {"force_nodes", r.ForceNodes != nil},
		{"tensor_split", r.TensorSplit != nil}, {"max_nodes", r.MaxNodes != nil}, {"extra_args", r.ExtraArgs != nil},
		{"host", r.Host != ""}, {"host_device_first", r.HostDeviceFirst != nil}, {"ctx_above_trained", r.CtxAboveTrained != nil},
		{"cmd", r.Cmd != ""}, {"check_endpoint", r.CheckEndpoint != ""},
		{"needs_mib", r.NeedsMiB != 0}, {"load_timeout", r.LoadTimeout != 0}, {"load_stall_timeout", r.LoadStallTimeout != nil},
	}
	for _, f := range notHere {
		if f.set {
			pf(f.field, "is not used by kind: script (the script's plan says it: needs, ready_timeout_s, nodes)")
		}
	}
}

// validateEnginePins checks the shape of a script profile's engines pins:
// engine and build names as the engine store spells them. Whether the store
// holds the build is not checked: it may change after the write, and a
// missing build fails the profile's plan with the script runtime's message.
func validateEnginePins(pins map[string]string, pf func(field, format string, a ...any)) {
	names := make([]string, 0, len(pins))
	for e := range pins {
		names = append(names, e)
	}
	sort.Strings(names)
	for _, e := range names {
		switch b := pins[e]; {
		case !enginestore.ValidName(e):
			pf("engines", "%q is not an engine name (lower-case letters, digits, '.', '_' and '-', at most 64)", e)
		case !enginestore.ValidName(b):
			pf("engines", "%s: %q is not a build name (lower-case letters, digits, '.', '_' and '-', at most 64)", e, b)
		}
	}
}
