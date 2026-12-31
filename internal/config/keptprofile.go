package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// A profile of a kind this version does not run (Supported) is carried as
// the JSON text it was read as and written back as that text, so every field
// it has survives, also one ProfileSpec does not name. The typed fields of
// such a ProfileSpec are for reading (its kind, names and description);
// changing one changes nothing that is written.

// plainSpec is ProfileSpec without its own decoding and encoding.
type plainSpec ProfileSpec

// Kept reports whether the profile is carried as text.
func (r *ProfileSpec) Kept() bool { return r != nil && r.kept != nil }

// KeptModel is the model file a kept profile names, "" when it names none: an
// older version's profiles have it in model.
func (r *ProfileSpec) KeptModel() string {
	if !r.Kept() {
		return ""
	}
	var v struct{ Model any }
	_ = json.Unmarshal(r.kept, &v)
	m, _ := v.Model.(string)
	return m
}

// UnmarshalJSON decodes a profile. A field ProfileSpec does not have is no
// error here: a reader that is strict asks UnknownFields.
func (r *ProfileSpec) UnmarshalJSON(b []byte) error {
	r.kept, r.unknown = nil, nil
	err := json.Unmarshal(b, (*plainSpec)(r))
	if err != nil { // decoding stopped at a bad field, perhaps before kind
		var k struct{ Kind any }
		_ = json.Unmarshal(b, &k)
		r.Kind, _ = k.Kind.(string)
	}
	if !Supported(r.Kind) {
		var text bytes.Buffer
		if err := json.Compact(&text, b); err != nil {
			return err
		}
		r.kept = text.Bytes() // a field of another type than here is that version's matter
		return nil
	}
	if err != nil {
		return err
	}
	unknownIn(b, reflect.TypeFor[plainSpec](), "", func(k string) { r.unknown = append(r.unknown, k) })
	sort.Strings(r.unknown)
	return nil
}

// MarshalJSON writes a kept profile as it was read.
func (r ProfileSpec) MarshalJSON() ([]byte, error) {
	if r.kept != nil {
		return r.kept, nil
	}
	return json.Marshal(plainSpec(r))
}

// UnknownFields is the error of a strict reader for the fields the decoded
// profile had and ProfileSpec does not.
func (r *ProfileSpec) UnknownFields() error {
	if r == nil || len(r.unknown) == 0 {
		return nil
	}
	return fmt.Errorf("json: unknown field %q", r.unknown[0])
}

// dropRetired forgets the retired fields the decoded profile had, and
// returns them.
func (r *ProfileSpec) dropRetired() (retired []string) {
	if r == nil {
		return nil
	}
	r.unknown = slices.DeleteFunc(r.unknown, func(k string) bool {
		if !slices.Contains(retiredProfileFields, k) {
			return false
		}
		retired = append(retired, k)
		return true
	})
	return retired
}

// UnmarshalYAML is UnmarshalJSON for the import of a YAML file, which is
// strict: a field a supported profile does not have is an error, unless it
// is a retired one, which is noted and ignored.
func (r *ProfileSpec) UnmarshalYAML(n *yaml.Node) error {
	r.kept, r.unknown = nil, nil
	retired, err := strictYAML(n, (*plainSpec)(r), "config.ProfileSpec", func(k string) bool { return slices.Contains(retiredProfileFields, k) })
	if Supported(r.Kind) {
		r.retired = retired
		return err
	}
	var v map[string]any
	if err := n.Decode(&v); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.UnmarshalJSON(b)
}

// strictYAML decodes the mapping n into the struct into points at, and
// refuses keys it has no field for, as yaml.Decoder.KnownFields does (which
// does not reach into a type that decodes itself). The keys isRetired names
// are returned instead.
func strictYAML(n *yaml.Node, into any, name string, isRetired func(string) bool) (retired []string, err error) {
	te := &yaml.TypeError{}
	if err := n.Decode(into); err != nil && !errors.As(err, &te) {
		return nil, err
	}
	known := map[string]bool{"<<": true}
	t := reflect.TypeOf(into).Elem()
	for i := range t.NumField() {
		k, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		known[k] = true
	}
	for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
		switch k := n.Content[i]; {
		case known[k.Value]:
		case isRetired(k.Value):
			retired = append(retired, k.Value)
		default:
			te.Errors = append(te.Errors, fmt.Sprintf("line %d: field %s not found in type %s", k.Line, k.Value, name))
		}
	}
	if len(te.Errors) > 0 {
		return retired, te
	}
	return retired, nil
}

// durationKeys are the fields of a stored profile that hold a duration: the
// same one may be written in several ways (10m, 10m0s; 0, 0s).
var durationKeys = []string{"ttl", "load_timeout", "stall_timeout", "load_stall_timeout"}

// sameKept reports whether two profiles, at least one of them kept, hold the
// same fields with the same values, in any order.
func sameKept(a, b *ProfileSpec) bool {
	x, y := keptFields(a), keptFields(b)
	return x != nil && reflect.DeepEqual(x, y)
}

func keptFields(p *ProfileSpec) (m map[string]any) {
	text, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	if json.Unmarshal(text, &m) != nil {
		return nil
	}
	for _, k := range durationKeys {
		switch v := m[k].(type) {
		case float64:
			if v == 0 {
				m[k] = "0s"
			}
		case string:
			if d, err := time.ParseDuration(v); err == nil {
				m[k] = d.String()
			}
		}
	}
	return m
}

// KeepStoredText gives each kept profile of d that before has with the same
// fields the text it has there: a client that sends a stored profile back in
// another order or spelling does not rewrite it.
func (d *Document) KeepStoredText(before *Document) {
	for id, p := range d.Profiles {
		if old := before.Profiles[id]; p.Kept() && old.Kept() && sameKept(old, p) {
			d.Profiles[id] = old
		}
	}
}
