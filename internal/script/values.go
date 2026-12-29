package script

import (
	"fmt"
	"sort"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// attrs is the shared part of the read-only value types below: a fixed,
// frozen attribute set.
type attrs struct {
	names []string
	vals  starlark.StringDict
}

func newAttrs(d starlark.StringDict) attrs {
	d.Freeze()
	return attrs{names: d.Keys(), vals: d} // Keys is sorted
}

func (a attrs) Attr(name string) (starlark.Value, error) {
	if v, ok := a.vals[name]; ok {
		return v, nil
	}
	return nil, nil // "has no .name field or method"
}
func (a attrs) AttrNames() []string { return a.names }

func strList(ss []string) *starlark.List {
	vs := make([]starlark.Value, len(ss))
	for i, s := range ss {
		vs[i] = starlark.String(s)
	}
	l := starlark.NewList(vs)
	l.Freeze()
	return l
}

// ---- node ----

type nodeValue struct {
	attrs
	f NodeFacts
	// linkRead is set when the script reads link_mbs (Plan.LinkRead).
	linkRead *bool
}

var _ starlark.HasAttrs = (*nodeValue)(nil)

func newNode(f NodeFacts, linkRead *bool) *nodeValue {
	if f.HeldBy == "" {
		f.FreeDeviceMiBIfEvicted, f.FreeRAMMiBIfEvicted = f.FreeDeviceMiB, f.FreeRAMMiB
	}
	n := &nodeValue{f: f, linkRead: linkRead}
	devs := make([]starlark.Value, len(f.Devices))
	for i, d := range f.Devices {
		devs[i] = starlarkstruct.FromStringDict(starlark.String("device"), starlark.StringDict{
			"kind":      starlark.String(d.Kind),
			"name":      starlark.String(d.Name),
			"total_mib": starlark.MakeInt64(d.TotalMiB),
			"free_mib":  starlark.MakeInt64(d.FreeMiB),
		})
	}
	dl := starlark.NewList(devs)
	n.attrs = newAttrs(starlark.StringDict{
		"name":                       starlark.String(f.Name),
		"id":                         starlark.String(f.ID),
		"platform":                   starlark.String(f.Platform),
		"tier":                       starlark.String(f.Tier),
		"free_device_mib":            starlark.MakeInt64(f.FreeDeviceMiB),
		"free_ram_mib":               starlark.MakeInt64(f.FreeRAMMiB),
		"held_by":                    starlark.String(f.HeldBy),
		"no_auto":                    starlark.Bool(f.NoAuto),
		"local":                      starlark.Bool(f.Local),
		"launches_off":               starlark.String(f.LaunchesOff),
		"free_device_mib_if_evicted": starlark.MakeInt64(f.FreeDeviceMiBIfEvicted),
		"free_ram_mib_if_evicted":    starlark.MakeInt64(f.FreeRAMMiBIfEvicted),
		"total_device_mib":           starlark.MakeInt64(f.TotalDeviceMiB),
		"shared_memory":              starlark.Bool(f.SharedMemory),
		"link_mbs":                   starlark.Float(f.LinkMBs),
		"devices":                    dl,
		"capabilities":               strList(f.Capabilities),
		"holds":                      starlark.NewBuiltin("holds", nodeHolds).BindReceiver(n),
	})
	return n
}

// Attr is attrs.Attr that notes a read of link_mbs: a plan that read it
// depends on the tiers' link speeds (Plan.LinkRead).
func (n *nodeValue) Attr(name string) (starlark.Value, error) {
	if name == "link_mbs" && n.linkRead != nil {
		*n.linkRead = true
	}
	return n.attrs.Attr(name)
}

func (n *nodeValue) String() string        { return fmt.Sprintf("node(%q)", n.f.ID) }
func (n *nodeValue) Type() string          { return "node" }
func (n *nodeValue) Freeze()               {}
func (n *nodeValue) Truth() starlark.Bool  { return true }
func (n *nodeValue) Hash() (uint32, error) { return starlark.String(n.f.ID).Hash() }

func (n *nodeValue) hasCap(c string) bool {
	for _, x := range n.f.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

func nodeHolds(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	n := b.Receiver().(*nodeValue)
	var ev *engineValue
	if err := starlark.UnpackPositionalArgs("holds", args, kwargs, 1, &ev); err != nil {
		return nil, invalidf("%v", err)
	}
	for _, s := range n.f.EngineSets {
		if s.Engine == ev.e.Name && s.Build == ev.e.Build {
			return starlark.True, nil
		}
	}
	return starlark.False, nil
}

// ---- engine ----

type engineValue struct {
	attrs
	e Engine
}

func newEngine(e Engine) *engineValue {
	plats := make([]string, 0, len(e.Platforms))
	for p, files := range e.Platforms {
		if len(files) > 0 {
			plats = append(plats, p)
		}
	}
	sort.Strings(plats)
	v := &engineValue{e: e}
	v.attrs = newAttrs(starlark.StringDict{
		"name":      starlark.String(e.Name),
		"build":     starlark.String(e.Build),
		"runtime":   starlark.String(e.Runtime),
		"image":     starlark.String(e.Image),
		"platforms": strList(plats),
		// digest(platform): what a role of this build runs on a node of
		// that platform (DigestFor), the digest its measurements are kept
		// under; an attribute, so a script can test for it with hasattr
		// and still run on a scheduler without it
		"digest": starlark.NewBuiltin("digest", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var platform string
			if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &platform); err != nil {
				return nil, err
			}
			return starlark.String(e.DigestFor(platform)), nil
		}),
	})
	return v
}

func (v *engineValue) String() string       { return fmt.Sprintf("engine(%q, %q)", v.e.Name, v.e.Build) }
func (v *engineValue) Type() string         { return "engine" }
func (v *engineValue) Freeze()              {}
func (v *engineValue) Truth() starlark.Bool { return true }
func (v *engineValue) Hash() (uint32, error) {
	return starlark.String(v.e.Name + "\x00" + v.e.Build).Hash()
}

// ---- file ----

// fileValue is the token files.path returns. str() of it is the agent
// placeholder {file:<rel>}; it concatenates with strings.
type fileValue struct {
	attrs
	rel string
}

var _ starlark.HasBinary = (*fileValue)(nil)

func newFile(rel string, sizeBytes int64) *fileValue {
	v := &fileValue{rel: rel}
	v.attrs = newAttrs(starlark.StringDict{
		"rel":        starlark.String(rel),
		"size_mib":   starlark.MakeInt64(mibUp(sizeBytes)),
		"size_bytes": starlark.MakeInt64(sizeBytes),
	})
	return v
}

// mibUp is bytes in MiB, rounded up: a file's size_mib.
func mibUp(b int64) int64 { return (b + (1<<20 - 1)) >> 20 }

// newStat is what files.stat returns for a file: a frozen struct.
func newStat(sizeBytes int64) starlark.Value {
	s := starlarkstruct.FromStringDict(starlark.String("stat"), starlark.StringDict{
		"size_bytes": starlark.MakeInt64(sizeBytes),
	})
	s.Freeze()
	return s
}

func (v *fileValue) token() string         { return "{file:" + v.rel + "}" }
func (v *fileValue) String() string        { return v.token() }
func (v *fileValue) Type() string          { return "file" }
func (v *fileValue) Freeze()               {}
func (v *fileValue) Truth() starlark.Bool  { return true }
func (v *fileValue) Hash() (uint32, error) { return starlark.String(v.token()).Hash() }

func (v *fileValue) Binary(op syntax.Token, y starlark.Value, side starlark.Side) (starlark.Value, error) {
	if op != syntax.PLUS {
		return nil, nil
	}
	s, ok := y.(starlark.String)
	if !ok {
		return nil, nil
	}
	if side == starlark.Left {
		return starlark.String(v.token() + string(s)), nil
	}
	return starlark.String(string(s) + v.token()), nil
}

// ---- need ----

type needValue struct {
	attrs
	n Need
}

var _ starlark.HasBinary = (*needValue)(nil)

func newNeed(n Need) *needValue {
	v := &needValue{n: n}
	v.attrs = newAttrs(starlark.StringDict{
		"device_mib": starlark.MakeInt64(n.DeviceMiB),
		"ram_mib":    starlark.MakeInt64(n.RAMMiB),
	})
	return v
}

func (v *needValue) String() string {
	return fmt.Sprintf("mem(device_mib=%d, ram_mib=%d)", v.n.DeviceMiB, v.n.RAMMiB)
}
func (v *needValue) Type() string         { return "mem" }
func (v *needValue) Freeze()              {}
func (v *needValue) Truth() starlark.Bool { return v.n != Need{} }
func (v *needValue) Hash() (uint32, error) {
	return starlark.String(v.String()).Hash()
}

// mem + mem adds the two needs.
func (v *needValue) Binary(op syntax.Token, y starlark.Value, _ starlark.Side) (starlark.Value, error) {
	o, ok := y.(*needValue)
	if op != syntax.PLUS || !ok {
		return nil, nil
	}
	return newNeed(Need{DeviceMiB: v.n.DeviceMiB + o.n.DeviceMiB, RAMMiB: v.n.RAMMiB + o.n.RAMMiB}), nil
}

// ---- role ----

type roleValue struct {
	attrs
	r Role
}

func newRole(r Role) *roleValue {
	v := &roleValue{r: r}
	v.attrs = newAttrs(starlark.StringDict{
		"name":    starlark.String(r.Name),
		"node":    starlark.String(r.Node),
		"engine":  starlark.String(r.Engine),
		"serves":  starlark.Bool(r.Serves),
		"needs":   newNeed(r.Needs),
		"shm_mib": starlark.MakeInt64(r.ShmMiB),
		"health":  starlark.String(r.Health),
	})
	return v
}

func (v *roleValue) String() string        { return fmt.Sprintf("role(%q)", v.r.Name) }
func (v *roleValue) Type() string          { return "role" }
func (v *roleValue) Freeze()               {}
func (v *roleValue) Truth() starlark.Bool  { return true }
func (v *roleValue) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable type: role") }

// ---- plan ----

type planValue struct{ p Plan }

func (v *planValue) String() string {
	return fmt.Sprintf("plan(%d roles, api=%q)", len(v.p.Roles), v.p.API)
}
func (v *planValue) Type() string          { return "plan" }
func (v *planValue) Freeze()               {}
func (v *planValue) Truth() starlark.Bool  { return true }
func (v *planValue) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable type: plan") }
