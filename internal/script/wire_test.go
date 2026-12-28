package script

import (
	"encoding/json"
	"strings"
	"testing"
)

const wireRole = `role("n1", engine("llama"), program = "server")`

// plan(request_defaults=, usage=): checked when the plan is made, kept on
// the plan, shown in its JSON; a plan without them has neither.
func TestPlanRequestDefaultsAndUsage(t *testing.T) {
	p := mustRun(t, newHost(), `def plan(req, fleet):
    return plan([`+wireRole+`], api = "chat",
                request_defaults = {"/stream_options/include_usage": True},
                usage = {"decode_tps": "/timings/predicted_per_second",
                         "tokens_in": ["/usage/prompt_tokens", "/timings/prompt_n + /timings/cache_n"],
                         "decode_ms": ()})
`)
	if p.RequestDefaults == nil || p.Usage == nil {
		t.Fatalf("%+v", p)
	}
	b, _ := json.Marshal(struct {
		D any `json:"d"`
		U any `json:"u"`
	}{p.RequestDefaults, p.Usage})
	want := `{"d":{"/stream_options/include_usage":true},"u":{"decode_ms":[],"decode_tps":["/timings/predicted_per_second"],` +
		`"prefill_ms":[],"prefill_tps":[],"tokens_in":["/usage/prompt_tokens","/timings/prompt_n + /timings/cache_n"],` +
		`"tokens_out":["/usage/completion_tokens","/usage/output_tokens"],` +
		`"tokens_reused":["/usage/prompt_tokens_details/cached_tokens","/usage/input_tokens_details/cached_tokens"]}}`
	if string(b) != want {
		t.Fatalf("%s\nwant %s", b, want)
	}

	plain := mustRun(t, newHost(), "def plan(req, fleet):\n    return plan(["+wireRole+"], api = \"chat\")\n")
	if plain.RequestDefaults != nil || plain.Usage != nil {
		t.Fatalf("%+v", plain)
	}
	if b, _ := json.Marshal(plain); strings.Contains(string(b), `"request_defaults"`) || strings.Contains(string(b), `"usage"`) {
		t.Fatalf("a plan without them shows them: %s", b)
	}
	empty := mustRun(t, newHost(), "def plan(req, fleet):\n    return plan(["+wireRole+"], api = \"images\", request_defaults = {}, usage = {})\n")
	if empty.RequestDefaults != nil || empty.Usage == nil {
		t.Fatalf("%+v", empty)
	}
}

func TestPlanRequestDefaultsAndUsageRefused(t *testing.T) {
	for _, c := range []struct{ args, sub string }{
		{`request_defaults = {"/temperature": True}`, `"/temperature" is not a key Potluck inserts`},
		{`request_defaults = {"/top_k": True}`, "never sampling or output settings"},
		{`request_defaults = {"/timings_per_token": False}`, "must be True"},
		{`request_defaults = {"/timings_per_token": 1}`, "must be True"},
		{`request_defaults = {1: True}`, "key 1 is not a string"},
		{`request_defaults = ["/timings_per_token"]`, "request_defaults must be a dict"},
		{`usage = {"tps": "/timings/predicted_per_second"}`, `"tps" is not a request-log field`},
		{`usage = {"decode_tps": 5}`, "decode_tps must be a JSON pointer or a list"},
		{`usage = {"decode_tps": [5]}`, "decode_tps[0] must be a JSON pointer"},
		{`usage = {"decode_tps": "/timings"}`, "names an object"},
		{`usage = {"decode_tps": "/timings/a + /timings/b"}`, "only a token count may be a sum"},
		{`usage = "x"`, "usage must be a dict"},
	} {
		_, err := runScript(t, newHost(), "def plan(req, fleet):\n    return plan(["+wireRole+"], api = \"chat\", "+c.args+")\n")
		wantErr(t, err, KindInvalid, c.sub)
	}
	for _, api := range []string{"images", "audio"} {
		_, err := runScript(t, newHost(), "def plan(req, fleet):\n    return plan(["+wireRole+"], api = \""+api+
			"\", request_defaults = {\"/stream_options/include_usage\": True})\n")
		wantErr(t, err, KindInvalid, `request_defaults are for api "chat" only`)
	}
}
