package wiremap

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestParseDefaultsAllowsOnlyReportingKeysSetToTrue(t *testing.T) {
	d, err := ParseDefaults(map[string]any{"/timings_per_token": true, "/stream_options/include_usage": true})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(d); string(b) != `{"/stream_options/include_usage":true,"/timings_per_token":true}` {
		t.Fatal(string(b))
	}
	if d, err := ParseDefaults(nil); d != nil || err != nil {
		t.Fatal(d, err)
	}
	for _, c := range []struct {
		m    map[string]any
		want string
	}{
		// sampling and output settings, top level and nested: never
		{map[string]any{"/temperature": true}, `"/temperature" is not a key Potluck inserts`},
		{map[string]any{"/min_p": true}, "not a key Potluck inserts"},
		{map[string]any{"/stream_options/include_usage": true, "/seed": true}, `"/seed" is not a key`},
		{map[string]any{"/chat_template_kwargs/enable_thinking": true}, "not a key Potluck inserts"},
		{map[string]any{"timings_per_token": true}, "not a key Potluck inserts"},
		// an allowed key with any value but true
		{map[string]any{"/timings_per_token": false}, "must be True"},
		{map[string]any{"/stream_options/include_usage": "True"}, "must be True"},
		{map[string]any{"/timings_per_token": 1}, "must be True"},
	} {
		_, err := ParseDefaults(c.m)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.m, err, c.want)
		}
	}
}

func mustDefaults(t *testing.T, keys ...string) *Defaults {
	t.Helper()
	m := map[string]any{}
	for _, k := range keys {
		m[k] = true
	}
	d, err := ParseDefaults(m)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A key goes in only where it is absent, right after its object's opening
// brace; every other byte stays; a body that is not a streamed JSON object
// is left as it is.
func TestDefaultsApply(t *testing.T) {
	both := mustDefaults(t, "/stream_options/include_usage", "/timings_per_token")
	usage := mustDefaults(t, "/stream_options/include_usage")
	for _, c := range []struct {
		d        *Defaults
		in, want string // want "" = untouched
	}{
		{usage, `{"model":"m","stream":true}`, `{"stream_options":{"include_usage":true},"model":"m","stream":true}`},
		{usage, `{"model":"m","stream":true,"stream_options":{}}`, `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`},
		{usage, `{"model":"m","stream":true,"stream_options": { "x":1 }}`, `{"model":"m","stream":true,"stream_options": {"include_usage":true, "x":1 }}`},
		{usage, `{"model":"m","stream":true,"stream_options":{"include_usage":false}}`, ""},
		{usage, `{"model":"m","stream":true,"stream_options":{"include_usage":null}}`, ""},
		{usage, `{"model":"m","stream":true,"stream_options":null}`, ""},
		{usage, `{"model":"m","stream":true,"stream_options":[1]}`, ""},
		{usage, `{"model":"m","stream":false}`, ""},
		{usage, `{"model":"m"}`, ""},
		{usage, `{"model":"m","stream":"true"}`, ""},
		{usage, `{"model":"m","messages":[{"stream":true}]}`, ""},
		{usage, `[{"stream":true}]`, ""},
		{usage, `not json {"stream":true}`, ""},
		{usage, `{"stream":true`, ""},
		{usage, ``, ""},
		// a repeated key: the last one is the one JSON readers use
		{usage, `{"stream":true,"stream_options":5,"stream_options":{"a":1}}`, `{"stream":true,"stream_options":5,"stream_options":{"include_usage":true,"a":1}}`},
		{both, "  \n{ \"stream\" : true , \"n\": 1.50}", "  \n{\"timings_per_token\":true,\"stream_options\":{\"include_usage\":true}, \"stream\" : true , \"n\": 1.50}"},
		{both, `{"stream":true,"timings_per_token":false}`, `{"stream_options":{"include_usage":true},"stream":true,"timings_per_token":false}`},
		{both, `{"stream":true,"timings_per_token":true,"stream_options":{"include_usage":true}}`, ""},
	} {
		out, ok := c.d.Apply([]byte(c.in))
		if c.want == "" {
			if ok || string(out) != c.in {
				t.Errorf("%q rewritten to %q", c.in, out)
			}
			continue
		}
		if !ok || string(out) != c.want || !json.Valid(out) {
			t.Errorf("%q -> %q %v, want %q", c.in, out, ok, c.want)
		}
	}
	var none *Defaults
	if out, ok := none.Apply([]byte(`{"stream":true}`)); ok || string(out) != `{"stream":true}` {
		t.Fatal("nil defaults changed a body")
	}
}

// What the client set is never changed: for any body, every value the
// client sent, at every depth (objects inside objects, false, null, 0,
// arrays), is still there and equal; the only difference is the keys that
// were absent, each set to true.
func TestDefaultsNeverOverrideAClientKey(t *testing.T) {
	d := mustDefaults(t, "/stream_options/include_usage", "/timings_per_token")
	for _, in := range []string{
		`{"stream":true,"timings_per_token":false}`,
		`{"stream":true,"timings_per_token":null}`,
		`{"stream":true,"timings_per_token":0,"stream_options":{"include_usage":false}}`,
		`{"stream":true,"stream_options":{"include_usage":false,"continuous_usage_stats":true}}`,
		`{"stream":true,"stream_options":{"include_usage":null}}`,
		`{"stream":true,"stream_options":{"include_usage":{"deep":{"deeper":false}}}}`,
		`{"stream":true,"stream_options":{"nested":{"include_usage":false},"x":[false,{"y":null}]}}`,
		`{"stream":true,"stream_options":false}`,
		`{"stream":true,"stream_options":[]}`,
		`{"stream":true,"temperature":0.2,"seed":42,"top_k":0,"min_p":0,"messages":[{"role":"user","content":"\"timings_per_token\":false"}]}`,
		`{"stream":true,"chat_template_kwargs":{"enable_thinking":false},"stream_options":{}}`,
	} {
		out, _ := d.Apply([]byte(in))
		var before, after map[string]any
		if json.Unmarshal([]byte(in), &before) != nil || json.Unmarshal(out, &after) != nil {
			t.Fatalf("%s -> %s", in, out)
		}
		keepsAll(t, in, "", before, after)
		// what was added is only the absent keys, each true
		added := map[string]any{}
		addedKeys(before, after, "", added)
		for k, v := range added {
			if _, ok := Insertable[k]; !ok || v != true {
				t.Errorf("%s: added %s = %v", in, k, v)
			}
		}
	}
}

// keepsAll: every member of before is in after, equal; objects are walked.
func keepsAll(t *testing.T, in, path string, before, after map[string]any) {
	t.Helper()
	for k, v := range before {
		av, ok := after[k]
		if !ok {
			t.Errorf("%s: %s/%s is gone", in, path, k)
			continue
		}
		bm, bok := v.(map[string]any)
		am, aok := av.(map[string]any)
		if bok && aok {
			keepsAll(t, in, path+"/"+k, bm, am)
			for ak := range am { // a key added inside a client object must be absent from it before
				if _, was := bm[ak]; !was && am[ak] != true {
					t.Errorf("%s: %s/%s/%s added as %v", in, path, k, ak, am[ak])
				}
			}
			continue
		}
		if !reflect.DeepEqual(av, v) {
			t.Errorf("%s: %s/%s was %v, now %v", in, path, k, v, av)
		}
	}
}

// addedKeys collects the pointers present in after but not in before.
func addedKeys(before, after map[string]any, path string, out map[string]any) {
	for k, av := range after {
		bv, ok := before[k]
		if !ok {
			if m, isObj := av.(map[string]any); isObj {
				for kk, vv := range m {
					out[path+"/"+k+"/"+kk] = vv
				}
				continue
			}
			out[path+"/"+k] = av
			continue
		}
		bm, bok := bv.(map[string]any)
		am, aok := av.(map[string]any)
		if bok && aok {
			addedKeys(bm, am, path+"/"+k, out)
		}
	}
}

func TestParseUsage(t *testing.T) {
	u, err := ParseUsage(map[string][]string{
		DecodeTPS: {"/timings/predicted_per_second"},
		TokensIn:  {"/usage/prompt_tokens", "/timings/prompt_n + /timings/cache_n"},
		DecodeMS:  {},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := u.Map()
	if len(m) != 7 || len(m[DecodeMS]) != 0 || m[TokensOut][0] != "/usage/completion_tokens" || len(m[TokensIn]) != 2 {
		t.Fatalf("%v", m)
	}
	for _, c := range []struct {
		m    map[string][]string
		want string
	}{
		{map[string][]string{"tps": {"/timings/x"}}, `"tps" is not a request-log field`},
		{map[string][]string{DecodeTPS: {"timings/x"}}, "must start with /"},
		{map[string][]string{DecodeTPS: {"/timings"}}, "names an object"},
		{map[string][]string{DecodeTPS: {"/timings//x"}}, "empty segment"},
		{map[string][]string{DecodeTPS: {"/timings/a~1b"}}, "may hold only"},
		{map[string][]string{DecodeTPS: {"/timings/" + strings.Repeat("a", 130)}}, "longer than 128"},
		{map[string][]string{DecodeTPS: {"/a/b/c/d/e/f/g/h/i"}}, "more than 8 segments"},
		{map[string][]string{DecodeTPS: {"/a/b", "/a/c", "/a/d", "/a/e", "/a/f"}}, "at most 4"},
		{map[string][]string{DecodeTPS: {"/a/b + /a/c"}}, "only a token count may be a sum"},
		{map[string][]string{TokensIn: {"/a/b + /a/c + /a/d + /a/e"}}, "at most 3"},
		{map[string][]string{TokensIn: {"/a/b + "}}, "must start with /"},
	} {
		_, err := ParseUsage(c.m)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.m, err, c.want)
		}
	}
}

func TestUsageRead(t *testing.T) {
	openai, err := ParseUsage(nil)
	if err != nil {
		t.Fatal(err)
	}
	tail := `data: {"choices":[{"delta":{"content":"x"}}],"usage":null}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":16}}}` + "\n\n"
	if f := openai.Read([]byte(tail)); f != (Figures{17, 16, 2, -1, -1, -1, -1}) {
		t.Fatalf("%+v", f)
	}
	responses := `{"usage":{"input_tokens":41,"input_tokens_details":{"cached_tokens":32},"output_tokens":7}}`
	if f := openai.Read([]byte(responses)); f != (Figures{41, 32, 7, -1, -1, -1, -1}) {
		t.Fatalf("%+v", f)
	}
	if f := openai.Read(nil); f != (Figures{-1, -1, -1, -1, -1, -1, -1}) {
		t.Fatalf("%+v", f)
	}

	u, err := ParseUsage(map[string][]string{
		TokensIn:     {"/usage/prompt_tokens", "/timings/prompt_n + /timings/cache_n"},
		TokensOut:    {"/stats/tokens/1"},
		DecodeTPS:    {"/timings/predicted_per_second"},
		PrefillTPS:   {"/timings/missing", "/timings/prompt_per_second"},
		TokensReused: {},
	})
	if err != nil {
		t.Fatal(err)
	}
	b := `{"timings":{"prompt_n":20,"cache_n":100,"predicted_per_second":-3.5,"prompt_per_second":0},"stats":{"tokens":[4,9]},` +
		`"usage":{"prompt_tokens":-1,"cached_tokens":5}}`
	if f := u.Read([]byte(b)); f != (Figures{120, -1, 9, 0, -3.5, -1, -1}) {
		t.Fatalf("%+v", f)
	}
	// a sum's first term must be there; a further term is added when it is
	if f := u.Read([]byte(`{"timings":{"prompt_n":20}}`)); f.TokensIn != 20 {
		t.Fatalf("%+v", f)
	}
	if f := u.Read([]byte(`{"timings":{"cache_n":100}}`)); f.TokensIn != -1 {
		t.Fatalf("%+v", f)
	}
	// an index past the end, a key in a string, a split object: nothing
	if f := u.Read([]byte(`{"stats":{"tokens":[4]},"x":"\"timings\":{\"prompt_n\":3}"}`)); f.TokensOut != -1 || f.TokensIn != -1 {
		t.Fatalf("%+v", f)
	}
}
