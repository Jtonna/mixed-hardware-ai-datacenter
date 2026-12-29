package snapshot

import (
	"encoding/json"
	"strings"
	"testing"
)

// The leaks the first review found (M4), one fixture each: the anonymizer
// removes every one, and Check finds every one in the raw input.
var leakCases = []struct {
	name, in string
	gone     []string // must not be in the output
	kept     []string // must be in the output
}{
	{"secret list", `{"api_keys": ["k1secretvalue"]}`, []string{"k1secretvalue"}, []string{`"redacted"`}},
	{"secret map", `{"tokens": {"someone": "tok-123"}}`, []string{"someone", "tok-123"}, []string{`"redacted-1":"redacted"`}},
	{"argv flag and value", `{"args": ["--api-key", "live-abcdef123456", "--port", "8080"]}`, []string{"live-abcdef123456"}, []string{`"--api-key","redacted","--port","8080"`}},
	{"argv flag=value", `{"args": ["--hf-token=abcdefghijk", "--max-tokens=512"]}`, []string{"abcdefghijk"}, []string{"--hf-token=redacted", "--max-tokens=512"}},
	{"flag in a string", `{"cmd": "llama-server --api-key abcdef123 -c 4096"}`, []string{"abcdef123"}, []string{"--api-key redacted -c 4096"}},
	{"env key prefix", `{"env": {"HF_HUB": "hf_abcdefghijklmnop", "GH": "ghp_abcdefghijklmnopqrst"}}`, []string{"hf_abcdefghijklmnop", "ghp_abcdefghijklmnopqrst"}, []string{`"HF_HUB":"redacted"`}},
	{"sk key in text", `{"note": "key sk-live-abcdef123456 here"}`, []string{"sk-live-abcdef123456"}, []string{"key redacted here"}},
	{"url user and password", `{"u": "http://someone:hunter2@nas01.example.net/x"}`, []string{"someone", "hunter2", "nas01"}, []string{"http://host-1/x"}},
	{"unc host", `{"p": "\\\\nas01\\share\\m.gguf"}`, []string{"nas01"}, []string{`\\\\host-1\\share`}},
	{"host and port", `{"a": "nas01:8080", "b": "see storebox:9000 now"}`, []string{"nas01", "storebox"}, []string{"host-1:8080", "host-2:9000"}},
	{"e-mail", `{"a": "someone@example.net", "b": "ssh someone@storebox"}`, []string{"someone", "storebox"}, []string{"email-1", "ssh email-2"}},
	{"bare and dotted mac", `{"a": "02000000ab01", "b": "0200.0000.ab02"}`, []string{"02000000ab01", "0200.0000.ab02"}, []string{"mac-1", "mac-2"}},
	{"model root", `{"m": "--model /srv/someone-models/qwen/q.gguf"}`, []string{"/srv/someone-models", "someone"}, []string{"--model /models/qwen/q.gguf"}},
}

func TestAnonymizerRemovesTheReviewedLeaks(t *testing.T) {
	for _, c := range leakCases {
		var v any
		if err := json.Unmarshal([]byte(c.in), &v); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// Check finds it in the raw input (the model root only with the
		// mapping: no pattern knows it)
		var known []string
		if c.name == "model root" {
			known = []string{"/srv/someone-models"}
		}
		if found, err := Check([]byte(c.in), known); err != nil || len(found) == 0 {
			t.Errorf("%s: Check passes the raw input %s (%v)", c.name, c.in, err)
		}
		a := newAnonymizer(nil, "/srv/someone-models", nil, "someone")
		b, _ := json.Marshal(a.value(v))
		out := string(b)
		for _, g := range c.gone {
			if strings.Contains(out, g) {
				t.Errorf("%s: %s still has %q", c.name, out, g)
			}
		}
		for _, k := range c.kept {
			if !strings.Contains(out, k) {
				t.Errorf("%s: %s lacks %q", c.name, out, k)
			}
		}
		real := []string{}
		for _, r := range a.mapping {
			real = append(real, r)
		}
		if found, err := Check(b, real); err != nil || len(found) > 0 {
			t.Errorf("%s: output %s not clean: %v %v", c.name, out, found, err)
		}
		for g, r := range a.mapping {
			if strings.Contains(r, "hunter2") || strings.Contains(r, "secret") || strings.HasPrefix(r, "hf_") {
				t.Errorf("%s: the mapping holds a secret: %s=%s", c.name, g, r)
			}
		}
	}
}

// What must not be touched: file positions, counted tokens, short numbers,
// times, versions, generic names and the generic model root.
func TestAnonymizerKeepsWhatNamesNoMachine(t *testing.T) {
	in := `{"pos": "profile.star:12:5: no_fit", "go": "place.go:229", "args": ["--max-tokens", "512", "-c", "4096"],
		"t": "2026-12-27T12:00:00Z", "n": "node-a:50052", "num": "123456789012", "v": "b4851", "lib": "@llama//lib/llama.star",
		"m": "/models/qwen/q.gguf", "h": "localhost:8080"}`
	var v any
	if err := json.Unmarshal([]byte(in), &v); err != nil {
		t.Fatal(err)
	}
	a := newAnonymizer([]rawNode{{ID: "node-a"}}, "/models", nil)
	b, _ := json.Marshal(a.value(v))
	var got, want map[string]any
	_ = json.Unmarshal(b, &got)
	_ = json.Unmarshal([]byte(in), &want)
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Errorf("changed:\n got %s\nwant %s", gb, wb)
	}
	if found, _ := Check([]byte(in), nil); len(found) > 0 {
		t.Errorf("Check flags clean input: %v", found)
	}
}
