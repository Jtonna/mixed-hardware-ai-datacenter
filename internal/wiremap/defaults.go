package wiremap

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Insertable is every key a plan's request_defaults may insert, as a JSON
// pointer. The limit is an allowlist on purpose: a list of refused
// sampling keys could never be complete (each engine adds its own:
// min_p, dry_*, xtc_*, mirostat, grammar, logit_bias...), and a key it
// missed would let a profile change what clients get. Every entry here
// asks the model server to REPORT more and changes nothing it generates;
// each is inserted only with the value true and only into a streamed
// request. Adding a key is a reviewed change to this list.
var Insertable = map[string]string{
	// Sent by: OpenAI-style servers (vLLM, and llama-server too). The
	// OpenAI API's standard request for a stream's token usage: one last
	// event with empty choices carries the usage object. It cannot change
	// generation: it only adds that event after the answer is complete.
	// Without it such a stream carries no token counts at all.
	"/stream_options/include_usage": "the final usage event of a stream",
	// Sent by: llama-server. This is the one key here that a single engine
	// defines: the one place an engine's wire key lives in core. It asks
	// for the server's timings on every streamed event, not only the last
	// one, so the request log shows tokens in and the prefill rate while
	// the request runs. It cannot change generation: the server adds a
	// "timings" object to each event and samples exactly as before.
	"/timings_per_token": "timings on every streamed event",
}

// Defaults are the keys a plan inserts into the requests it serves.
type Defaults struct {
	keys []pointer // sorted by pointer
}

// ParseDefaults checks a plan's request_defaults: each key an Insertable
// pointer, each value true.
func ParseDefaults(m map[string]any) (*Defaults, error) {
	if len(m) == 0 {
		return nil, nil
	}
	d := &Defaults{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if _, ok := Insertable[k]; !ok {
			return nil, fmt.Errorf("%q is not a key Potluck inserts; it inserts only reporting keys, never sampling or output settings (allowed: %s)",
				k, strings.Join(slices.Sorted(maps.Keys(Insertable)), ", "))
		}
		if v, ok := m[k].(bool); !ok || !v {
			return nil, fmt.Errorf("%q must be True (a default only asks the model server to report more), got %v", k, m[k])
		}
		p, err := parsePointer(k)
		if err != nil {
			return nil, err
		}
		d.keys = append(d.keys, p)
	}
	return d, nil
}

// Map is the defaults as a plan names them (key to true).
func (d *Defaults) Map() map[string]bool {
	if d == nil {
		return nil
	}
	out := make(map[string]bool, len(d.keys))
	for _, k := range d.keys {
		out[k.raw] = true
	}
	return out
}

// MarshalJSON writes the defaults as the plan named them.
func (d *Defaults) MarshalJSON() ([]byte, error) { return json.Marshal(d.Map()) }

// Apply inserts every key the body lacks into a streamed JSON request
// ("stream": true at the top). A key is inserted only where it is absent:
// what the client sent is never changed. The new members go in right
// after the opening brace of their object, as "key":true followed by a
// comma when the object has other members; every other byte stays as
// sent. A nested key whose parent object is absent gets that object
// ("stream_options":{"include_usage":true}); a parent that is not an
// object is left alone. Anything else (no stream, not a JSON object) is
// untouched. It reports whether the body changed.
func (d *Defaults) Apply(body []byte) ([]byte, bool) {
	if d == nil || !streamed(body) {
		return body, false
	}
	changed := false
	for _, k := range d.keys {
		if out, ok := insert(body, k.segs); ok {
			body, changed = out, true
		}
	}
	return body, changed
}

// streamed: body is a JSON object whose top-level "stream" is true.
func streamed(body []byte) bool {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return false
	}
	stream, ok := top["stream"]
	return ok && string(bytes.TrimSpace(stream)) == "true"
}

// insert puts segs (the last one set to true) into the object that starts
// body's top level, creating missing parent objects.
func insert(body []byte, segs []string) ([]byte, bool) {
	at := len(body) - len(bytes.TrimLeft(body, " \t\r\n")) // the top-level '{'
	for i, seg := range segs {
		start, found := member(body, at, seg)
		if !found {
			return insertAfterBrace(body, at, nested(segs[i:])), true
		}
		if i == len(segs)-1 || start >= len(body) || body[start] != '{' {
			return body, false // set already, or a parent that is not an object
		}
		at = start
	}
	return body, false
}

// nested is `"a":{"b":true}` for a, b.
func nested(segs []string) string {
	q, _ := json.Marshal(segs[0])
	if len(segs) == 1 {
		return string(q) + ":true"
	}
	return string(q) + ":{" + nested(segs[1:]) + "}"
}

// insertAfterBrace puts member right after the '{' at body[at], with a
// comma when the object has members.
func insertAfterBrace(body []byte, at int, member string) []byte {
	rest := bytes.TrimLeft(body[at+1:], " \t\r\n")
	if len(rest) > 0 && rest[0] != '}' {
		member += ","
	}
	out := make([]byte, 0, len(body)+len(member))
	out = append(out, body[:at+1]...)
	out = append(out, member...)
	return append(out, body[at+1:]...)
}

// member finds key in the JSON object starting at body[at] and returns
// the offset of its value (of the last one, when the key repeats, as
// encoding/json reads it).
func member(body []byte, at int, key string) (start int, found bool) {
	dec := json.NewDecoder(bytes.NewReader(body[at:]))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return 0, false
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return 0, false
		}
		name, _ := t.(string)
		off := at + int(dec.InputOffset())
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return 0, false
		}
		if name == key {
			v := bytes.TrimLeft(body[off:], " \t\r\n")
			if len(v) == 0 || v[0] != ':' {
				return 0, false
			}
			v = bytes.TrimLeft(v[1:], " \t\r\n")
			start, found = len(body)-len(v), true
		}
	}
	return start, found
}
