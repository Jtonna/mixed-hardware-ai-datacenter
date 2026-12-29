package wiremap

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// inserted checks that out is in with exactly the spans ins put in, at the
// offsets the rewrite chose, and nothing else changed: every byte of in is
// in out, in order, and what lies between them is the inserted members.
func inserted(t *testing.T, in, out string, ins ...string) {
	t.Helper()
	rest := out
	for _, s := range ins {
		i := strings.Index(rest, s)
		if i < 0 {
			t.Fatalf("%q -> %q: %q not inserted", in, out, s)
		}
		rest = rest[:i] + rest[i+len(s):]
	}
	if rest != in {
		t.Fatalf("%q -> %q: outside the inserts it is %q", in, out, rest)
	}
}

// Every byte outside the inserted member stays as the client sent it, on
// plain bodies of every shape; a body that is not plain (a key twice, an
// escaped key name, a BOM, more than one value) is passed on unchanged.
func TestDefaultsKeepEveryOtherByte(t *testing.T) {
	timings := mustDefaults(t, "/timings_per_token")
	usage := mustDefaults(t, "/stream_options/include_usage")
	both := mustDefaults(t, "/stream_options/include_usage", "/timings_per_token")
	for _, c := range []struct {
		d   *Defaults
		in  string
		ins []string // nil: unchanged
	}{
		{timings, `{"stream":true}`, []string{`"timings_per_token":true,`}},
		{timings, "\n\t  {\"stream\" :\ttrue }\r\n", []string{`"timings_per_token":true,`}},
		{timings, `{"stream":true,"messages":[{"content":"a \"b\" \\\" \\\\ \u00e9 \ud83d\ude00 \"stream\":false"}]}`, []string{`"timings_per_token":true,`}},
		{timings, `{"model":"é","stream":true,"x":{"y":[1,{"z":"}"}]},"n":-1.5e+3}`, []string{`"timings_per_token":true,`}},
		{usage, `{"stream":true,"stream_options":{ "continuous_usage_stats" : true }}`, []string{`"include_usage":true,`}},
		{usage, `{"stream":true,"stream_options":{}}`, []string{`"include_usage":true`}},
		{usage, `{"stream":true,"stream_options":{ }}`, []string{`"include_usage":true`}},
		{both, `{"stream":true}`, []string{`"stream_options":{"include_usage":true},`, `"timings_per_token":true,`}},

		// not plain: no insert, the body as it was
		{timings, `{"stream":true,"stream":true}`, nil},
		{timings, `{"stream":false,"stream":true}`, nil},
		{timings, `{"stream":true,"model":"a","model":"b"}`, nil},
		{timings, `{"stre\u0061m":true}`, nil},
		{timings, `{"stream":true,"timings_per_t\u006fken":false}`, nil},
		{timings, `{"stream":true,"a\"b":1}`, nil},
		{usage, `{"stream":true,"stream_op\u0074ions":{}}`, nil},
		{usage, `{"stream":true,"stream_options":{"include_us\u0061ge":false}}`, nil},
		{usage, `{"stream":true,"stream_options":{"a":1,"a":2}}`, nil},
		{both, `{"stream":true,"stream_options":{"a":1,"a":2}}`, []string{`"timings_per_token":true,`}}, // the top level is plain
		{timings, "\xef\xbb\xbf{\"stream\":true}", nil},
		{timings, `{"stream":true} {"stream":true}`, nil},
		{timings, `{"stream":true}x`, nil},
		{timings, `{"stream":tru}`, nil},
		{timings, `{"stream": true`, nil},
		{timings, "{\"stream\":true,\"s\":\"\xff\"}", nil}, // invalid UTF-8 is still valid to json.Valid; see below
	} {
		out, ok := c.d.Apply([]byte(c.in))
		if c.ins == nil {
			if c.in == "{\"stream\":true,\"s\":\"\xff\"}" {
				// encoding/json accepts invalid UTF-8 in strings; then it is
				// plain, and the bytes still stay.
				if ok {
					inserted(t, c.in, string(out), `"timings_per_token":true,`)
				}
				continue
			}
			if ok || string(out) != c.in {
				t.Errorf("%q changed to %q", c.in, out)
			}
			continue
		}
		if !ok {
			t.Errorf("%q not changed", c.in)
			continue
		}
		inserted(t, c.in, string(out), c.ins...)
		if !json.Valid(out) {
			t.Errorf("%q -> %q is not JSON", c.in, out)
		}
	}
}

// For any body, each key on its own: unchanged, or the body with one
// member put in right after an opening brace of an object (with a comma
// when that object had members), as valid JSON; a second rewrite changes
// nothing. Both keys together are the two one after the other.
func FuzzDefaultsApply(f *testing.F) {
	for _, s := range []string{
		`{"stream":true}`, `{"stream":true,"stream_options":{}}`, ` {"stream" : true, "a":[1,"\"",{}]}`,
		`{"stream":true,"stream":false}`, `{"stre\u0061m":true}`, "\xef\xbb\xbf{\"stream\":true}",
		`{"stream":true,"stream_options":null}`, `{"stream":true,"timings_per_token":false}`,
		`{"stream":true,"stream_options":{"x":"\"include_usage\":true"}}`,
	} {
		f.Add(s)
	}
	timings := mustDefaults(f, "/timings_per_token")
	usage := mustDefaults(f, "/stream_options/include_usage")
	both := mustDefaults(f, "/stream_options/include_usage", "/timings_per_token")
	one := func(t *testing.T, d *Defaults, in string, members ...string) string {
		out, ok := d.Apply([]byte(in))
		if !ok {
			if string(out) != in {
				t.Fatalf("%q changed to %q without saying so", in, out)
			}
			return in
		}
		if !json.Valid(out) {
			t.Fatalf("%q -> %q is not JSON", in, out)
		}
		grown := len(out) - len(in)
		for q := 1; q <= len(in); q++ {
			if in[q-1] != '{' {
				continue
			}
			for _, m := range members {
				for _, x := range []string{m, m + ","} {
					if len(x) == grown && in[:q]+x+in[q:] == string(out) {
						if again, ok := d.Apply(out); ok || !bytes.Equal(again, out) {
							t.Fatalf("%q -> %q -> %q", in, out, again)
						}
						return string(out)
					}
				}
			}
		}
		t.Fatalf("%q -> %q is not the body with one member inserted after a brace", in, out)
		return ""
	}
	f.Fuzz(func(t *testing.T, in string) {
		one(t, timings, in, `"timings_per_token":true`)
		mid := one(t, usage, in, `"stream_options":{"include_usage":true}`, `"include_usage":true`)
		out, _ := both.Apply([]byte(in))
		if want, _ := timings.Apply([]byte(mid)); !bytes.Equal(out, want) {
			t.Fatalf("%q: both keys %q, one after the other %q", in, out, want)
		}
	})
}
