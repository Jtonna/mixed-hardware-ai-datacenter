package benchspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Groups (a group entry may name another group), and what stored recipes hold.
// A recipe is a benchmark an older version made, which takes inputs (model,
// context, placement and options) instead of naming a fixed profile. Recipes
// are read, with the inputs and matrix entries of stored groups, and not
// written or run. When a run is queued its group is expanded (ExpandGroup)
// into a flat list.

// recipesGone is why a write with inputs or a matrix is refused.
const recipesGone = "recipes are not supported any more; name a profile"

// Limits of the data model.
const (
	MaxPlacementNodes = 16   // any:N and nodes:...
	MaxExpandedItems  = 1000 // entries of a group once expanded
	MaxGroupDepth     = 8    // groups inside groups
)

// Placement modes.
const (
	PlaceAuto  = "auto"  // let Potluck choose
	PlaceAll   = "all"   // every zone that can take a load
	PlaceAny   = "any"   // any N zones
	PlaceNodes = "nodes" // these zones
)

var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// Placement says where the model of a recipe goes. Agent zones only (decision
// D29): the runner picks among the agent nodes that are not excluded and are
// not the scheduler's own machine. Written as a string: "auto", "all",
// "any:2", "nodes:ps5-1,ps5-4"; an object {"any": 2}, {"all": true},
// {"auto": true} or {"nodes": [...]} is read too.
type Placement struct {
	Mode  string
	N     int
	Nodes []string
}

// String is the written form.
func (p Placement) String() string {
	switch p.Mode {
	case PlaceAny:
		return fmt.Sprintf("any:%d", p.N)
	case PlaceNodes:
		return "nodes:" + strings.Join(p.Nodes, ",")
	case "":
		return PlaceAuto
	}
	return p.Mode
}

// Validate checks the placement.
func (p Placement) Validate() error {
	switch p.Mode {
	case PlaceAuto, PlaceAll:
	case PlaceAny:
		if p.N < 1 || p.N > MaxPlacementNodes {
			return fmt.Errorf("placement any:N needs N from 1 to %d, got %d", MaxPlacementNodes, p.N)
		}
	case PlaceNodes:
		if len(p.Nodes) == 0 || len(p.Nodes) > MaxPlacementNodes {
			return fmt.Errorf("placement nodes: needs 1 to %d zone names", MaxPlacementNodes)
		}
		seen := map[string]bool{}
		for _, n := range p.Nodes {
			if !nodeNameRe.MatchString(n) {
				return fmt.Errorf("placement nodes: %q is not a node name or id", n)
			}
			if seen[n] {
				return fmt.Errorf("placement nodes: %q is listed twice", n)
			}
			seen[n] = true
		}
	default:
		return fmt.Errorf("placement %q is not known: auto, all, any:N or nodes:a,b", p.Mode)
	}
	return nil
}

func parsePlacement(s string) (Placement, error) {
	s = strings.TrimSpace(s)
	switch {
	case s == PlaceAuto || s == PlaceAll:
		return Placement{Mode: s}, nil
	case strings.HasPrefix(s, "any:"):
		n, err := strconv.Atoi(strings.TrimPrefix(s, "any:"))
		if err != nil {
			return Placement{}, fmt.Errorf("placement %q: any:N needs a number", s)
		}
		return Placement{Mode: PlaceAny, N: n}, nil
	case strings.HasPrefix(s, "nodes:"):
		var nodes []string
		for _, n := range strings.Split(strings.TrimPrefix(s, "nodes:"), ",") {
			if n = strings.TrimSpace(n); n != "" {
				nodes = append(nodes, n)
			}
		}
		return Placement{Mode: PlaceNodes, Nodes: nodes}, nil
	}
	return Placement{}, fmt.Errorf("placement %q is not known: auto, all, any:N or nodes:a,b", s)
}

type placementObj struct {
	Auto  bool     `json:"auto,omitempty" yaml:"auto,omitempty"`
	All   bool     `json:"all,omitempty" yaml:"all,omitempty"`
	Any   int      `json:"any,omitempty" yaml:"any,omitempty"`
	Nodes []string `json:"nodes,omitempty" yaml:"nodes,omitempty"`
}

func (o placementObj) placement() (Placement, error) {
	var out []Placement
	if o.Auto {
		out = append(out, Placement{Mode: PlaceAuto})
	}
	if o.All {
		out = append(out, Placement{Mode: PlaceAll})
	}
	if o.Any != 0 {
		out = append(out, Placement{Mode: PlaceAny, N: o.Any})
	}
	if o.Nodes != nil {
		out = append(out, Placement{Mode: PlaceNodes, Nodes: o.Nodes})
	}
	if len(out) != 1 {
		return Placement{}, errors.New("placement: give exactly one of auto, all, any or nodes")
	}
	return out[0], nil
}

// MarshalJSON writes the string form.
func (p Placement) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }

// UnmarshalJSON reads the string or the object form.
func (p *Placement) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := parsePlacement(s)
		if err != nil {
			return err
		}
		*p = v
		return nil
	}
	var o placementObj
	if err := DecodeStrict(b, &o); err != nil {
		return fmt.Errorf("placement: %w", err)
	}
	v, err := o.placement()
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// MarshalYAML writes the string form.
func (p Placement) MarshalYAML() (any, error) { return p.String(), nil }

// UnmarshalYAML reads a scalar or a mapping.
func (p *Placement) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		v, err := parsePlacement(n.Value)
		if err != nil {
			return err
		}
		*p = v
		return nil
	}
	var o placementObj
	if err := n.Decode(&o); err != nil {
		return err
	}
	v, err := o.placement()
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// Inputs are what a recipe needs: the model file, the context per slot, the
// placement, and the options thinking (false turns the model's reasoning
// off), kv_quant and flash_attn. On a benchmark they are its defaults; on a
// group entry they fill in or override them.
type Inputs struct {
	Model     string     `json:"model,omitempty" yaml:"model,omitempty"`
	Ctx       int        `json:"ctx,omitempty" yaml:"ctx,omitempty"`
	Placement *Placement `json:"placement,omitempty" yaml:"placement,omitempty"`
	Thinking  *bool      `json:"thinking,omitempty" yaml:"thinking,omitempty"`
	KVQuant   string     `json:"kv_quant,omitempty" yaml:"kv_quant,omitempty"`
	FlashAttn *bool      `json:"flash_attn,omitempty" yaml:"flash_attn,omitempty"`
}

// Place is the placement, auto when none is given.
func (in Inputs) Place() Placement {
	if in.Placement == nil {
		return Placement{Mode: PlaceAuto}
	}
	return *in.Placement
}

// Matrix makes one group entry stand for many: every combination of the
// values given, model outermost, then placement, ctx and thinking.
type Matrix struct {
	Model     []string    `json:"model,omitempty" yaml:"model,omitempty"`
	Placement []Placement `json:"placement,omitempty" yaml:"placement,omitempty"`
	Ctx       []int       `json:"ctx,omitempty" yaml:"ctx,omitempty"`
	Thinking  []bool      `json:"thinking,omitempty" yaml:"thinking,omitempty"`
}

// entryJSON is the object form of a group entry that is not an inline
// benchmark: {"benchmark": id, "inputs": {...}, "matrix": {...}} or {"group": id}.
type entryJSON struct {
	Benchmark string  `json:"benchmark,omitempty" yaml:"benchmark,omitempty"`
	Group     string  `json:"group,omitempty" yaml:"group,omitempty"`
	Inputs    *Inputs `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Matrix    *Matrix `json:"matrix,omitempty" yaml:"matrix,omitempty"`
}

func (i SuiteItem) isEntry() bool { return i.Group != "" || i.Inputs != nil || i.Matrix != nil }

func (i *SuiteItem) fromEntry(e entryJSON) {
	*i = SuiteItem{Ref: e.Benchmark, Group: e.Group, Inputs: e.Inputs, Matrix: e.Matrix}
}

func hasEntryKey(b []byte) bool {
	var keys map[string]json.RawMessage
	if json.Unmarshal(b, &keys) != nil {
		return false
	}
	_, b1 := keys["benchmark"]
	_, g1 := keys["group"]
	return b1 || g1
}

// GroupLookup finds a stored group (suite) by id.
type GroupLookup func(id string) (*Suite, bool)

// IsRecipe says whether the benchmark takes inputs instead of a fixed profile.
func (b *Benchmark) IsRecipe() bool { return b.Inputs != nil && !b.IsParallel() }

// groupPath checks that group id can be reached without a cycle back to
// self and no deeper than MaxGroupDepth.
func groupPath(self, id string, groups GroupLookup, depth int, seen map[string]bool) error {
	if id == self || seen[id] {
		return fmt.Errorf("group %q contains itself (through %q)", self, id)
	}
	if depth > MaxGroupDepth {
		return fmt.Errorf("groups are nested deeper than %d", MaxGroupDepth)
	}
	g, ok := groups(id)
	if !ok {
		return fmt.Errorf("%q is not a group", id)
	}
	seen[id] = true
	defer delete(seen, id)
	for _, it := range g.Benchmarks {
		if it.Group != "" {
			if err := groupPath(self, it.Group, groups, depth+1, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateEntry checks the data-model parts of a group entry.
func (s *Suite) validateEntry(i int, it SuiteItem, groups GroupLookup, add func(string, ...any)) {
	p := fmt.Sprintf("benchmarks[%d]", i)
	if it.Group != "" {
		switch {
		case it.Ref != "":
			add("%s: an entry names a benchmark or group, not both", p)
		case it.Inputs != nil || it.Matrix != nil:
			add("%s: a group entry takes no inputs or matrix (its own entries have them)", p)
		case groups == nil:
			add("%s: %q is not a group", p, it.Group)
		default:
			if err := groupPath(s.ID, it.Group, groups, 1, map[string]bool{}); err != nil {
				add("%s: %v", p, err)
			}
		}
		return
	}
	if it.Inputs != nil {
		add("%s: inputs: %s", p, recipesGone)
	}
	if it.Matrix != nil {
		add("%s: matrix: %s", p, recipesGone)
	}
}

// ValidateGroup is Validate for a group that may contain other groups:
// groups finds them (nil: a group entry is refused).
func (s *Suite) ValidateGroup(profileOK func(string) bool, look Lookup, groups GroupLookup) error {
	err := s.validate(profileOK, look)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	add := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	for i, it := range s.Benchmarks {
		s.validateEntry(i, it, groups, add)
	}
	return errors.Join(errs...)
}

// ExpandGroup is the flat list a run of the group executes: nested groups
// spliced in where they stand, everything else as it was. A stored recipe stays
// one entry, without the entry's inputs or matrix; the run refuses it. The
// group itself is not changed; the copy keeps its options.
func ExpandGroup(s *Suite, look Lookup, groups GroupLookup) (*Suite, error) {
	out := *s
	out.Benchmarks = nil
	var walk func(g *Suite, depth int, path []string) error
	walk = func(g *Suite, depth int, path []string) error {
		for i, it := range g.Benchmarks {
			if len(out.Benchmarks) > MaxExpandedItems {
				return fmt.Errorf("the group expands to more than %d benchmarks", MaxExpandedItems)
			}
			where := fmt.Sprintf("%s: benchmarks[%d]", strings.Join(path, " > "), i)
			if it.Group != "" {
				if depth >= MaxGroupDepth {
					return fmt.Errorf("%s: groups are nested deeper than %d", where, MaxGroupDepth)
				}
				for _, id := range path {
					if id == it.Group {
						return fmt.Errorf("%s: group %q contains itself", where, it.Group)
					}
				}
				var inner *Suite
				var ok bool
				if groups != nil {
					inner, ok = groups(it.Group)
				}
				if !ok {
					return fmt.Errorf("%s: %q is not a group", where, it.Group)
				}
				if err := walk(inner, depth+1, append(path, it.Group)); err != nil {
					return err
				}
				continue
			}
			b := it.Inline
			if b == nil {
				var ok bool
				if look != nil {
					b, ok = look(it.Ref)
				}
				if !ok {
					// Left for the caller to report, as before groups existed.
					out.Benchmarks = append(out.Benchmarks, SuiteItem{Ref: it.Ref})
					continue
				}
			}
			if !b.IsRecipe() && (it.Inputs != nil || it.Matrix != nil) {
				return fmt.Errorf("%s: benchmark %q has a fixed profile and takes no inputs", where, b.ID)
			}
			out.Benchmarks = append(out.Benchmarks, SuiteItem{Ref: it.Ref, Inline: it.Inline})
		}
		return nil
	}
	if err := walk(s, 0, []string{s.ID}); err != nil {
		return nil, err
	}
	if len(out.Benchmarks) > MaxExpandedItems {
		return nil, fmt.Errorf("the group expands to %d benchmarks, more than %d", len(out.Benchmarks), MaxExpandedItems)
	}
	return &out, nil
}
