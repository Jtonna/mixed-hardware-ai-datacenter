package script

import (
	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// wireOptions checks plan(request_defaults=, usage=) (package wiremap):
//
//	request_defaults = {"/stream_options/include_usage": True}
//	usage = {"decode_tps": "/timings/predicted_per_second",
//	         "tokens_in": ["/usage/prompt_tokens", "/timings/prompt_n + /timings/cache_n"]}
//
// request_defaults only for api "chat": the images and audio families
// have no streamed text to report on (and audio bodies are multipart,
// never rewritten). usage for any family.
func wireOptions(api string, defaultsV, usageV starlark.Value) (*wiremap.Defaults, *wiremap.Usage, error) {
	var defaults *wiremap.Defaults
	if defaultsV != starlark.None {
		d, ok := defaultsV.(*starlark.Dict)
		if !ok {
			return nil, nil, invalidf("plan: request_defaults must be a dict of JSON pointer to True, got %s", defaultsV.Type())
		}
		if api != "chat" && d.Len() > 0 {
			return nil, nil, invalidf("plan: request_defaults are for api \"chat\" only (the %s family has no streamed text to report on)", api)
		}
		m := map[string]any{}
		for _, kv := range d.Items() {
			k, ok := starlark.AsString(kv[0])
			if !ok {
				return nil, nil, invalidf("plan: request_defaults: key %s is not a string", kv[0])
			}
			if b, ok := kv[1].(starlark.Bool); ok {
				m[k] = bool(b)
			} else {
				m[k] = kv[1].String()
			}
		}
		var err error
		if defaults, err = wiremap.ParseDefaults(m); err != nil {
			return nil, nil, invalidf("plan: request_defaults: %v", err)
		}
	}
	var usage *wiremap.Usage
	if usageV != starlark.None {
		d, ok := usageV.(*starlark.Dict)
		if !ok {
			return nil, nil, invalidf("plan: usage must be a dict of request-log field to JSON pointer, got %s", usageV.Type())
		}
		m := map[string][]string{}
		for _, kv := range d.Items() {
			k, ok := starlark.AsString(kv[0])
			if !ok {
				return nil, nil, invalidf("plan: usage: key %s is not a string", kv[0])
			}
			alts, err := pointerList(k, kv[1])
			if err != nil {
				return nil, nil, err
			}
			m[k] = alts
		}
		var err error
		if usage, err = wiremap.ParseUsage(m); err != nil {
			return nil, nil, invalidf("plan: usage: %v", err)
		}
	}
	return defaults, usage, nil
}

// pointerList is one usage field's value: a string, or a list of strings.
func pointerList(field string, v starlark.Value) ([]string, error) {
	if s, ok := starlark.AsString(v); ok {
		return []string{s}, nil
	}
	l, ok := v.(starlark.Indexable)
	if !ok {
		return nil, invalidf("plan: usage: %s must be a JSON pointer or a list of them, got %s", field, v.Type())
	}
	out := make([]string, 0, l.Len())
	for i := 0; i < l.Len(); i++ {
		s, ok := starlark.AsString(l.Index(i))
		if !ok {
			return nil, invalidf("plan: usage: %s[%d] must be a JSON pointer, got %s", field, i, l.Index(i).Type())
		}
		out = append(out, s)
	}
	return out, nil
}
