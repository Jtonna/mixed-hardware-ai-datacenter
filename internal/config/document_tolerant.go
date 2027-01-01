package config

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// ParseStoredDocument decodes a document read from the configuration store.
// Unlike ParseDocument (what clients send, which stays strict) it tolerates
// fields this version does not know: a newer version may have written them
// (an optional profile field, a setting, a tier field). Everything known is
// kept; the unknown fields are dropped from the result and named in
// unknown, sorted, with map keys as * and list positions as []
// ("profiles.*.description", "settings.new_key"). A setting, recovery or
// fleet key the schema does not know counts as unknown too: Build would
// refuse it. Broken JSON is still an error.
func ParseStoredDocument(b []byte) (d *Document, unknown []string, err error) {
	d = NewDocument()
	if err := json.Unmarshal(b, d); err != nil {
		return nil, nil, fmt.Errorf("configuration document: %w", err)
	}
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			unknown = append(unknown, p)
		}
	}
	for k := range RetiredSettings {
		delete(d.Settings, k) // a retired key is dropped; it is not unknown (RetiredSettingsIn names it)
	}
	unknownIn(json.RawMessage(b), reflect.TypeOf(Document{}), "", func(p string) {
		if f, ok := strings.CutPrefix(p, "profiles.*."); ok && slices.Contains(retiredProfileFields, f) {
			return
		}
		add(p)
	})
	for _, sc := range []struct {
		scope string
		m     map[string]any
	}{{ScopeSettings, d.Settings}, {ScopeRecovery, d.Recovery}, {ScopeFleet, d.Fleet}} {
		for k := range sc.m {
			if _, ok := findField(sc.scope, k); !ok {
				add(sc.scope + "." + k)
				delete(sc.m, k)
			}
		}
	}
	for _, p := range d.Profiles {
		if p != nil {
			p.unknown = nil // named above, and dropped
		}
	}
	sort.Strings(unknown)
	d.Normalize()
	return d, unknown, nil
}

// RetiredSettingError is the refusal of a client's write of a retired
// setting; nil for any other key.
func RetiredSettingError(scope, key string) error {
	if why := RetiredSettings[key]; why != "" && scope == ScopeSettings {
		return fmt.Errorf("the setting %q is retired: %s", key, why)
	}
	return nil
}

// RetiredSettingsIn names the retired settings a stored document still has,
// sorted: the scheduler says once at start that they are ignored.
func RetiredSettingsIn(b []byte) []string {
	var d struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(b, &d) != nil {
		return nil // ParseStoredDocument reports it
	}
	var out []string
	for k := range d.Settings {
		if RetiredSettings[k] != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// RetiredSettings are settings an earlier release had and this one removed.
// A stored document that has one still opens: the key is dropped without
// counting as an unknown field (so writes need no force), and the next
// revision is stored without it. What a client sends stays strict: a PATCH
// with a retired key is refused, and told that it is retired
// (RetiredSettingError).
var RetiredSettings = map[string]string{
	"ui_model_actions":             "v47 and v48: a page switch for Load, Unload and Force unload (default true); the page always has them now",
	"server_bin":                   "it named a program whose build was compared with the served release at start; the check is gone",
	"requests_live_timings":        "a command profile's request is sent as the client sent it; a client that wants live prompt figures sends \"timings_per_token\": true itself",
	"device_overhead_mib":          builtinOnly,
	"cache_ram_mib":                builtinOnly,
	"local_device":                 builtinOnly,
	"forced_fit_check":             builtinOnly,
	"load_stall_timeout":           builtinOnly,
	"split_skew_margin":            builtinOnly,
	"estimate_margin":              builtinOnly,
	"fill_reserve_kib_per_token":   builtinOnly,
	"margin_estimated_percent":     builtinOnly,
	"margin_estimated_min_mib":     builtinOnly,
	"host_overhead_mib":            builtinOnly,
	"host_overhead_setting_only":   builtinOnly,
	"host_no_mmap":                 builtinOnly,
	"device_overhead_setting_only": builtinOnly,
	"node_host_cache_ram_mib":      builtinOnly,
	"ctx_checkpoints":              builtinOnly,
	"count_host_memory":            builtinOnly,
	"node_memory_projection":       builtinOnly,
	"fit_params_bin":               builtinOnly,
	"auto_host":                    builtinOnly,
	"host_device_first":            builtinOnly,
	"host_lazy_resident_mib":       builtinOnly,
	"checkpoint_near_min_step":     builtinOnly,
	"ctx_checkpoints_device":       builtinOnly,
	"max_pool":                     "no profile this version runs reads it: a command profile has one node, a script states its own limit",
	"worker_model_dir":             "a profile script says itself whether its helpers read the model files; set it in the script or in engine_settings",
}

// builtinOnly is why the settings of the built-in profiles are retired.
const builtinOnly = "only profiles run by the scheduler's built-in engine used it; those were removed"

// retiredProfileFields are the fields only a built-in profile used, those
// a command profile could have without effect, and those no engine ever
// read (build, files). One in a stored
// document is dropped as a retired setting is; what a client sends stays
// strict.
var retiredProfileFields = []string{"model", "ctx", "parallel", "kv_quant", "flash_attn", "allow_tiers", "force_nodes", "tensor_split", "extra_args", "max_nodes", "ctx_above_trained", "load_stall_timeout", "host", "host_device_first", "build", "files"}

var (
	jsonUnmarshaler = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
	textUnmarshaler = reflect.TypeOf((*encoding.TextUnmarshaler)(nil)).Elem()
)

// unknownIn calls add with the path of every object key in raw that
// decoding into type t ignores (encoding/json's rules: the json tag name,
// else the field name, matched without regard to case; "-" is never set).
// A type that decodes itself, an interface or a map of interfaces takes
// anything.
func unknownIn(raw json.RawMessage, t reflect.Type, path string, add func(string)) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[ProfileSpec]() {
		var k struct{ Kind string }
		_ = json.Unmarshal(raw, &k)
		if !Supported(k.Kind) {
			return // kept whole: no field of it is dropped (keptprofile.go)
		}
	} else if reflect.PointerTo(t).Implements(jsonUnmarshaler) || reflect.PointerTo(t).Implements(textUnmarshaler) {
		return
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return
	}
	join := func(k string) string {
		if path == "" {
			return k
		}
		return path + "." + k
	}
	switch t.Kind() {
	case reflect.Struct:
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return
		}
		fields := jsonFields(t)
		for k, v := range obj {
			f, ok := fields[k]
			if !ok {
				for name, ff := range fields {
					if strings.EqualFold(name, k) {
						f, ok = ff, true
						break
					}
				}
			}
			if !ok {
				add(join(k))
				continue
			}
			unknownIn(v, f.Type, join(k), add)
		}
	case reflect.Map:
		if t.Elem().Kind() == reflect.Interface {
			return
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) != nil {
			return
		}
		for _, v := range obj {
			unknownIn(v, t.Elem(), join("*"), add)
		}
	case reflect.Slice, reflect.Array:
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) != nil {
			return
		}
		for _, v := range list {
			unknownIn(v, t.Elem(), path+"[]", add)
		}
	}
}

// jsonFields maps the JSON names of t's fields to the fields, with the
// fields of embedded structs promoted.
func jsonFields(t reflect.Type) map[string]reflect.StructField {
	out := map[string]reflect.StructField{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				for k, v := range jsonFields(ft) {
					if _, dup := out[k]; !dup {
						out[k] = v
					}
				}
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f
	}
	return out
}
