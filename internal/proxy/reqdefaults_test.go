package proxy

import (
	"bytes"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// request_defaults {"/timings_per_token": True} rewrites every body exactly
// as the built-in AddTimingsPerToken does, byte for byte, and leaves alone
// every body it leaves alone.
func TestDefaultsTimingsPerTokenMatchTheBuiltInRewrite(t *testing.T) {
	d, err := wiremap.ParseDefaults(map[string]any{"/timings_per_token": true})
	if err != nil {
		t.Fatal(err)
	}
	bodies := []string{
		`{"model":"m","stream":true,"messages":[]}`,
		"  \n{ \"stream\" : true , \"n\": 1.50}",
		"\t{\"stream\":true}",
		`{"model":"m","stream":false}`,
		`{"model":"m"}`,
		`{"model":"m","stream":"true"}`,
		`{"model":"m","stream":true,"timings_per_token":false}`,
		`{"model":"m","stream":true,"timings_per_token":true}`,
		`{"model":"m","stream":true,"timings_per_token":null}`,
		`{"model":"m","messages":[{"stream":true}]}`,
		`{"model":"m","stream":true,"stream_options":{"include_usage":true}}`,
		`{"model":"m","stream":true,"stream":false}`,
		`{"model":"m","stream": true }`,
		`[{"stream":true}]`,
		`not json {"stream":true}`,
		`{"stream":true`,
		`{"stream":true}  trailing`,
		``,
	}
	// Bodies that are not plain JSON, where the defaults insert nothing on
	// purpose (which member a reader takes is its own choice): the
	// built-in rewrite reads them as encoding/json does.
	notPlain := []string{
		`{"model":"m","stream":false,"stream":true}`,
		`{"model":"m","stre\u0061m":true}`,
	}
	same := 0
	for _, b := range notPlain {
		if _, ok := addTimingsPerToken([]byte(b)); !ok {
			t.Errorf("%q: the built-in rewrite left it alone", b)
		}
		if out, ok := d.Apply([]byte(b)); ok || string(out) != b {
			t.Errorf("%q: defaults rewrote it to %q", b, out)
		}
	}
	for _, b := range bodies {
		want, wantOK := addTimingsPerToken([]byte(b))
		if !wantOK {
			want = []byte(b)
		}
		got, gotOK := d.Apply([]byte(b))
		if gotOK != wantOK || !bytes.Equal(got, want) {
			t.Errorf("%q: defaults %q %v, built-in %q %v", b, got, gotOK, want, wantOK)
			continue
		}
		same++
	}
	if same != len(bodies) || same < 18 {
		t.Fatalf("%d of %d bodies the same", same, len(bodies))
	}

	// Through Extracted: the body and its length follow; a second rewrite
	// (or the built-in one after it) does nothing; multipart is never touched.
	e := &Extracted{data: []byte(`{"model":"m","stream":true}`)}
	if !e.ApplyDefaults(d) || e.ApplyDefaults(d) || e.AddTimingsPerToken() || !e.Rewritten() || e.BufferedBytes() != int64(len(e.data)) {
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
