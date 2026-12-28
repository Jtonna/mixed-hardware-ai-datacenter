package config

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// Engine settings (engine_settings: {<engine>: {<key>: <scalar>}}) are
// values for an engine's profile scripts, read with engine_settings(name).
// The core never interprets a key: it checks the shape only, keeps them in
// the revisioned document like any other setting, and hands each script
// the snapshot of the configuration it plans with.

// EngineSettingKeyRE is the spelling of an engine setting's key.
var EngineSettingKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Limits of the engine_settings section.
const (
	MaxEngineSettingKeys  = 64   // keys per engine
	MaxEngineSettingBytes = 1024 // bytes of a string value
)

// engineSettingsOf is the section as the scripts get it: every value a
// string, a bool, an int64 (a whole number, however it was written) or a
// float64, in a fresh map. problems lists what is not allowed; such a
// value is left out.
func engineSettingsOf(raw map[string]map[string]any) (map[string]map[string]any, []string) {
	out := map[string]map[string]any{}
	var problems []string
	engines := make([]string, 0, len(raw))
	for e := range raw {
		engines = append(engines, e)
	}
	sort.Strings(engines)
	for _, e := range engines {
		if !enginestore.ValidName(e) {
			problems = append(problems, fmt.Sprintf("engine_settings: %q is not an engine name (lower-case letters, digits, '.', '_' and '-', at most 64)", e))
			continue
		}
		kv := raw[e]
		if len(kv) > MaxEngineSettingKeys {
			problems = append(problems, fmt.Sprintf("engine_settings: %s: %d keys; at most %d", e, len(kv), MaxEngineSettingKeys))
			continue
		}
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		m := map[string]any{}
		for _, k := range keys {
			if !EngineSettingKeyRE.MatchString(k) {
				problems = append(problems, fmt.Sprintf("engine_settings: %s: %q is not a key (a lower-case letter, then lower-case letters, digits or '_', at most 64)", e, k))
				continue
			}
			v, err := engineSettingValue(kv[k])
			if err != nil {
				problems = append(problems, fmt.Sprintf("engine_settings: %s: %s: %v", e, k, err))
				continue
			}
			m[k] = v
		}
		out[e] = m
	}
	return out, problems
}

// engineSettingValue is v as a scalar of the section, or why it is not one.
func engineSettingValue(v any) (any, error) {
	whole := func(f float64) (any, error) {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("must be a finite number")
		}
		if f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return int64(f), nil
		}
		return f, nil
	}
	switch x := v.(type) {
	case string:
		switch {
		case len(x) > MaxEngineSettingBytes:
			return nil, fmt.Errorf("is %d bytes; at most %d", len(x), MaxEngineSettingBytes)
		case strings.ContainsFunc(x, unicode.IsControl):
			return nil, fmt.Errorf("must be one line of text (no line breaks or control characters)")
		}
		return x, nil
	case bool:
		return x, nil
	case int:
		return int64(x), nil
	case int64:
		return x, nil
	case uint64:
		if x > math.MaxInt64 {
			return nil, fmt.Errorf("is too large")
		}
		return int64(x), nil
	case float64:
		return whole(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, err := x.Float64()
		if err != nil {
			return nil, fmt.Errorf("is not a number: %v", err)
		}
		return whole(f)
	case nil:
		return nil, fmt.Errorf("has no value (null)")
	}
	return nil, fmt.Errorf("must be a string, a number or a boolean, got %T (lists and objects are not allowed)", v)
}

// EngineSettingsFor is a copy of engine e's settings (nil when none).
func (c *Config) EngineSettingsFor(e string) map[string]any {
	m, ok := c.EngineSettings[e]
	if !ok {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
