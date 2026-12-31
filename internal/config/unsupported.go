package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// This version runs profiles of kind script and command. A stored profile of
// another kind, or of none (an older version ran those with its built-in
// engine), is not supported: it stays in the stored document as it is and
// goes into Config.Unsupported instead of Config.Profiles, so nothing loads,
// plans or projects it. A write may keep such a profile unchanged
// (Options.KeepUnsupported) or delete it, never make or change one.

// builtinOn is the switch the tests of the built-in engine's code use until
// that code goes: with it a built-in profile is supported. Shipped code
// never sets it (builtin_guard_test.go). The scheduler the end-to-end tests
// build has it on by its build tag (builtin_e2e.go).
var builtinOn atomic.Bool

// BuiltinForTests turns the switch on or off for tests only, and returns
// what it was.
func BuiltinForTests(on bool) (was bool) { return builtinOn.Swap(on) }

// Supported reports whether this version runs profiles of the kind as it is
// written in a profile ("" when none is).
func Supported(kind string) bool {
	switch core.Kind(kind) {
	case core.KindScript, core.KindCommand:
		return true
	case core.KindLlama, "":
		return builtinOn.Load()
	}
	return false
}

// KeepAllUnsupported is an Options.KeepUnsupported for reading a stored
// document: nothing in it is a new write.
func KeepAllUnsupported(string, *ProfileSpec) bool { return true }

// SameSpec reports whether two profiles are written the same.
func SameSpec(a, b *ProfileSpec) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

// BuiltinRemoved is why a profile of kind llama, or of none, is refused.
const BuiltinRemoved = "built-in llama profiles were removed; this version runs kind script and command"

// UnsupportedText is what every answer says of a profile this version does
// not run: the refusal of a write or a use, its entry in the profile list,
// and the warning of a rollback or restore that puts one back.
func UnsupportedText(id string, kind core.Kind) string {
	if kind == core.KindLlama || kind == "" {
		return fmt.Sprintf("profile %q: kind: %s. It is kept as stored: export or delete it.", id, BuiltinRemoved)
	}
	return fmt.Sprintf("profile %q: kind: unknown kind %q; this version runs kind script and command.", id, kind)
}

// ResolveUnsupported finds a stored profile this version does not run by
// name or alias.
func (c *Config) ResolveUnsupported(name string) (*core.Profile, bool) {
	if p := c.Unsupported[name]; p != nil {
		return p, true
	}
	for _, p := range c.Unsupported {
		for _, a := range p.Aliases {
			if a == name {
				return p, true
			}
		}
	}
	return nil, false
}

// NotFoundText is why Resolve finds nothing under name: the profile is
// stored but not supported, or there is none.
func (c *Config) NotFoundText(name string) string {
	if p, ok := c.ResolveUnsupported(name); ok {
		return UnsupportedText(p.Name, p.Kind)
	}
	return fmt.Sprintf("model %q not found", name)
}

// addProfiles puts the document's profiles into Profiles and Unsupported.
// refused are the unsupported ones o does not let the write keep.
func (c *Config) addProfiles(specs map[string]*ProfileSpec, o Options) (raws map[string]*ProfileSpec, refused []error) {
	raws = map[string]*ProfileSpec{}
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rp := specs[name]
		if rp == nil {
			rp = &ProfileSpec{}
		}
		if Supported(rp.Kind) {
			raws[name] = rp
			c.Profiles[name] = rp.toCore(name)
			continue
		}
		p := rp.toCore(name)
		c.Unsupported[name] = p
		if o.KeepUnsupported == nil || !o.KeepUnsupported(name, rp) {
			refused = append(refused, fmt.Errorf("%s", UnsupportedText(name, core.Kind(rp.Kind))))
		}
	}
	return raws, refused
}
