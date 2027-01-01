package proxy

import (
	"bytes"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// request_defaults {"/timings_per_token": True} inserts the key after the
// opening brace of a stream's body and leaves the rest byte for byte; every
// other body it leaves alone.
func TestDefaultsTimingsPerToken(t *testing.T) {
	d, err := wiremap.ParseDefaults(map[string]any{"/timings_per_token": true})
	if err != nil {
		t.Fatal(err)
	}
	// want "" is a body left as it is.
	cases := []struct{ body, want string }{
		{`{"model":"m","stream":true,"messages":[]}`, `{"timings_per_token":true,"model":"m","stream":true,"messages":[]}`},
		{"  \n{ \"stream\" : true , \"n\": 1.50}", "  \n{\"timings_per_token\":true, \"stream\" : true , \"n\": 1.50}"},
		{"\t{\"stream\":true}", "\t{\"timings_per_token\":true,\"stream\":true}"},
		{`{"model":"m","stream":false}`, ""},
		{`{"model":"m"}`, ""},
		{`{"model":"m","stream":"true"}`, ""},
		{`{"model":"m","stream":true,"timings_per_token":false}`, ""},
		{`{"model":"m","stream":true,"timings_per_token":true}`, ""},
		{`{"model":"m","stream":true,"timings_per_token":null}`, ""},
		{`{"model":"m","messages":[{"stream":true}]}`, ""},
		{`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`, `{"timings_per_token":true,"model":"m","stream":true,"stream_options":{"include_usage":true}}`},
		{`{"model":"m","stream":true,"stream":false}`, ""},
		{`{"model":"m","stream": true }`, `{"timings_per_token":true,"model":"m","stream": true }`},
		{`[{"stream":true}]`, ""},
		{`not json {"stream":true}`, ""},
		{`{"stream":true`, ""},
		{`{"stream":true}  trailing`, ""},
		{``, ""},
	}
	// Bodies that are not plain JSON, where the defaults insert nothing on
	// purpose (which member a reader takes is its own choice).
	notPlain := []string{
		`{"model":"m","stream":false,"stream":true}`,
		`{"model":"m","stre\u0061m":true}`,
	}
	for _, b := range notPlain {
		if out, ok := d.Apply([]byte(b)); ok || string(out) != b {
			t.Errorf("%q: defaults rewrote it to %q", b, out)
		}
	}
	for _, c := range cases {
		want, wantOK := c.want, c.want != ""
		if !wantOK {
			want = c.body
		}
		got, gotOK := d.Apply([]byte(c.body))
		if gotOK != wantOK || string(got) != want {
			t.Errorf("%q: got %q %v, want %q %v", c.body, got, gotOK, want, wantOK)
		}
	}

	// Through Extracted: the body and its length follow; a second rewrite
	// does nothing; multipart is never touched.
	e := &Extracted{data: []byte(`{"model":"m","stream":true}`)}
	if !e.ApplyDefaults(d) || e.ApplyDefaults(d) || !e.Rewritten() || e.BufferedBytes() != int64(len(e.data)) {
		t.Fatalf("%+v", e)
	}
	var out bytes.Buffer
	out.ReadFrom(e.Body)
	if out.String() != `{"timings_per_token":true,"model":"m","stream":true}` {
		t.Fatal(out.String())
	}
	if (&Extracted{}).ApplyDefaults(d) {
		t.Fatal("a multipart body rewritten")
	}
}
