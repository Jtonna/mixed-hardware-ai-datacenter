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
	// Without it such a stream carries no token counts at all. The client
	// receives that extra event too (choices empty, before [DONE]): a
	// client that did not ask for it and reads choices[0] of every event
	// fails on it (docs/script-profiles.md, "What the client sees").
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
// object is left alone. It reports whether the body changed.
//
// Only a plain body is changed. Anything else is passed on as it is: not
// one JSON object (with JSON whitespace around it at most; a BOM is not
// whitespace), no top-level "stream": true, or an object the insert
// decides on (the top level, and each parent of a nested key) that names
// a key twice or spells a key with an escape. For those, which member a
// reader takes is the reader's choice, so no insert is safe.
//
// The cost is one validation and one scan of the body that skips the
// values it does not need (a long prompt string is passed over with
// IndexByte), and one copy per inserted key.
func (d *Defaults) Apply(body []byte) ([]byte, bool) {
	if d == nil {
		return body, false
	}
	at := skipSpace(body, 0) // the top-level '{'
	if at >= len(body) || body[at] != '{' || !json.Valid(body) {
		return body, false
	}
	top, ok := members(body, at)
	if !ok {
		return body, false
	}
	if s, set := top["stream"]; !set || string(body[s.val:s.end]) != "true" {
		return body, false
	}
	changed := false
	for _, k := range d.keys {
		if out, ok := insert(body, at, k.segs, top); ok {
			body, changed, top = out, true, nil // the offsets moved
		}
	}
	return body, changed
}

// insert puts segs (the last one set to true) into the object at body[at],
// creating missing parent objects. body is valid JSON; top, when not nil,
// is that object's members.
func insert(body []byte, at int, segs []string, top map[string]member) ([]byte, bool) {
	for i, seg := range segs {
		ms, ok := top, top != nil
		if i > 0 || !ok {
			ms, ok = members(body, at)
		}
		if !ok {
			return body, false // not plain
		}
		m, found := ms[seg]
		if !found {
			return insertAfterBrace(body, at, nested(segs[i:])), true
		}
		if i == len(segs)-1 || body[m.val] != '{' {
			return body, false // set already, or a parent that is not an object
		}
		at = m.val
	}
	return body, false
}

// member is where one member's value lies in the body: body[val:end].
type member struct{ val, end int }

// members reads the object whose '{' is body[at], in a body json.Valid
// accepted, skipping over the values. ok is false when the object is not
// plain: a key spelt with an escape, or a key that appears twice.
func members(body []byte, at int) (map[string]member, bool) {
	ms := map[string]member{}
	i := skipSpace(body, at+1)
	if body[i] == '}' {
		return ms, true
	}
	for {
		end := skipString(body, i) // body[i] is the key's '"'
		key := body[i+1 : end-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			return nil, false
		}
		if _, dup := ms[string(key)]; dup {
			return nil, false
		}
		i = skipSpace(body, skipSpace(body, end)+1) // past the ':'
		v := member{val: i, end: skipValue(body, i)}
		ms[string(key)] = v
		i = skipSpace(body, v.end)
		if body[i] == '}' {
			return ms, true
		}
		i = skipSpace(body, i+1) // past the ','
	}
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

// skipString returns the offset just past the string whose '"' is b[i].
func skipString(b []byte, i int) int {
	i++
	for {
		q := bytes.IndexByte(b[i:], '"')
		if q < 0 {
			return len(b) // not reached in valid JSON
		}
		i += q
		bs := 0 // backslashes right before the quote: odd means escaped
		for j := i - 1; j >= 0 && b[j] == '\\'; j-- {
			bs++
		}
		i++
		if bs%2 == 0 {
			return i
		}
	}
}

// skipValue returns the offset just past the value that starts at b[i], in
// valid JSON.
func skipValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				i = skipString(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return len(b)
	}
	for i < len(b) { // a number, true, false or null
		switch b[i] {
		case ',', '}', ']', ' ', '\t', '\r', '\n':
			return i
		}
		i++
	}
	return i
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
