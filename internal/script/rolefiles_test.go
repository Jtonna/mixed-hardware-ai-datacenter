package script

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// role(files=...) and role(ready_timeout_s=...): a role's own model files
// and ready timeout, in place of the plan's (the role wins).

func roleSrc(roleKw string) string {
	return `
def plan(req, fleet):
    e = engine("llama")
    model = files.path("models/qwen.gguf")
    w = role("n2", e, program = "rpc-server", name = "w1", args = ["--port", PORT]` + roleKw + `)
    h = role("n1", e, program = "server", name = "host", serves = True,
             args = ["-m", model, "--port", PORT, "--rpc", addr("w1")])
    return plan([w, h], api = "chat", ready_timeout_s = 120)
`
}

func TestRoleFiles(t *testing.T) {
	for _, c := range []struct {
		name, kw string
		own      []string // nil: the role has no list of its own
		got      []string // FilesOf the worker
		plan     []string // the plan's files
	}{
		{"default: the plan's files", "", nil, []string{"models/qwen.gguf"}, []string{"models/qwen.gguf"}},
		{"none", ", files = []", []string{}, []string{}, []string{"models/qwen.gguf"}},
		{"a file value", `, files = [files.path("models/qwen.gguf")]`, []string{"models/qwen.gguf"}, []string{"models/qwen.gguf"}, []string{"models/qwen.gguf"}},
		{"a catalog path, sorted, no repeats; it joins the plan's files", `, files = ["models/sdxl.safetensors", files.path("models/qwen.gguf"), "models/sdxl.safetensors"]`,
			[]string{"models/qwen.gguf", "models/sdxl.safetensors"}, []string{"models/qwen.gguf", "models/sdxl.safetensors"}, []string{"models/qwen.gguf", "models/sdxl.safetensors"}},
		{"a tuple", `, files = ()`, []string{}, []string{}, []string{"models/qwen.gguf"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := runScript(t, newHost(), roleSrc(c.kw))
			if err != nil {
				t.Fatal(err)
			}
			w := p.Roles[0]
			if (w.Files == nil) != (c.own == nil) || !slices.Equal(w.Files, c.own) {
				t.Fatalf("worker's own files %#v, want %#v", w.Files, c.own)
			}
			if got := p.FilesOf(w); !slices.Equal(got, c.got) || (got == nil) != (c.got == nil) {
				t.Fatalf("FilesOf worker %#v, want %#v", got, c.got)
			}
			if !slices.Equal(p.Files, c.plan) {
				t.Fatalf("plan files %v, want %v", p.Files, c.plan)
			}
			if h := p.Roles[1]; h.Files != nil || !slices.Equal(p.FilesOf(h), p.Files) {
				t.Fatalf("the host keeps the plan's files: %#v", h.Files)
			}
		})
	}
}

func TestRoleFilesRefused(t *testing.T) {
	for _, c := range []struct{ name, kw, want string }{
		{"unknown path", `, files = ["models/none.gguf"]`, `role w1: files[0]: the catalog has no file "models/none.gguf"`},
		{"traversal", `, files = ["models/../models/qwen.gguf"]`, `role w1: files[0]: the catalog has no file "models/../models/qwen.gguf"`},
		{"absolute", `, files = ["/models/qwen.gguf"]`, `role w1: files[0]: the catalog has no file "/models/qwen.gguf"`},
		{"wrong case", `, files = ["models/Qwen.gguf"]`, `role w1: files[0]: the catalog has no file "models/Qwen.gguf"`},
		{"a string, not a list", `, files = "models/qwen.gguf"`, "role w1: files must be a list of files (files.path) or catalog paths, got string"},
		{"a dict", `, files = {}`, "role w1: files must be a list"},
		{"an int in the list", `, files = [3]`, "role w1: files[0] is a int, not a file (files.path) or a catalog path"},
		{"a bad name", `, files = ["a{b}"]`, `role w1: files[0]: bad file name "a{b}"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := runScript(t, newHost(), roleSrc(c.kw))
			if se, ok := err.(*Error); !ok || se.Kind != KindInvalid || !strings.Contains(se.Msg, c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "files.path:") {
				t.Fatalf("the script called role(files=), not files.path: %v", err)
			}
		})
	}
}

// A bad catalog path names the builtin the script called: files.path for
// files.path, the role for role(files=) and for a {file:} placeholder.
func TestCatalogPathErrorNamesItsBuiltin(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`files.path("models/none")`, `files.path: the catalog has no file "models/none"`},
		{`files.path("a{b}")`, `files.path: bad file name "a{b}"`},
		{`role("n1", engine("llama"), program = "server", name = "w", files = ["models/none"])`, `role w: files[0]: the catalog has no file "models/none"`},
		{`role("n1", engine("llama"), program = "server", name = "w", args = ["{file:models/none}"])`, `role w: {file:models/none}: the catalog has no file "models/none"`},
	} {
		_, err := runScript(t, newHost(), "def plan(req, fleet):\n    "+c.body+"\n")
		if se, ok := err.(*Error); !ok || se.Kind != KindInvalid || !strings.Contains(se.Msg, c.want) {
			t.Errorf("%s: got %v, want %q", c.body, err, c.want)
		}
		if strings.HasPrefix(c.body, "role") && strings.Contains(err.Error(), "files.path:") {
			t.Errorf("%s: %v names files.path", c.body, err)
		}
	}
}

func TestRoleReadyTimeout(t *testing.T) {
	p, err := runScript(t, newHost(), roleSrc(", ready_timeout_s = 900"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Roles[0].ReadyTimeoutS != 900 || p.ReadyTimeoutOf(p.Roles[0]) != 900 {
		t.Fatalf("worker %+v", p.Roles[0])
	}
	if p.Roles[1].ReadyTimeoutS != 0 || p.ReadyTimeoutOf(p.Roles[1]) != 120 {
		t.Fatalf("host keeps the plan's: %+v", p.Roles[1])
	}
	// shorter than the plan's: the role wins too
	if p, err := runScript(t, newHost(), roleSrc(", ready_timeout_s = 5")); err != nil || p.ReadyTimeoutOf(p.Roles[0]) != 5 {
		t.Fatalf("%v %+v", err, p.Roles)
	}
	for _, c := range []struct{ kw, want string }{
		{", ready_timeout_s = 0", "role w1: ready_timeout_s must be between 1 and 9223372036, got 0"},
		{", ready_timeout_s = -3", "role w1: ready_timeout_s must be between 1 and 9223372036, got -3"},
		{", ready_timeout_s = 9223372037", "role w1: ready_timeout_s must be between 1 and 9223372036, got 9223372037"},
		{`, ready_timeout_s = "60"`, "role w1: ready_timeout_s must be an int, got string"},
	} {
		_, err := runScript(t, newHost(), roleSrc(c.kw))
		if se, ok := err.(*Error); !ok || se.Kind != KindInvalid || !strings.Contains(se.Msg, c.want) {
			t.Errorf("%s: got %v, want %q", c.kw, err, c.want)
		}
	}
	if p, err := runScript(t, newHost(), roleSrc(", ready_timeout_s = 86400")); err != nil || p.Roles[0].ReadyTimeoutS != 86400 {
		t.Fatalf("the upper bound is allowed: %v", err)
	}
}

// A role's own limit with the plan's left out: the role has its own, the
// other role the plan's default (600).
func TestRoleReadyTimeoutWithThePlanDefault(t *testing.T) {
	src := strings.Replace(roleSrc(", ready_timeout_s = 45"), `, ready_timeout_s = 120)`, `)`, 1)
	p, err := runScript(t, newHost(), src)
	if err != nil {
		t.Fatal(err)
	}
	if p.ReadyTimeoutS != 600 || p.ReadyTimeoutOf(p.Roles[0]) != 45 || p.ReadyTimeoutOf(p.Roles[1]) != 600 {
		t.Fatalf("plan %d, worker %d, host %d", p.ReadyTimeoutS, p.ReadyTimeoutOf(p.Roles[0]), p.ReadyTimeoutOf(p.Roles[1]))
	}
}

// A plan whose roles leave both out is what it was before: no role carries
// files or a timeout, and its JSON has neither key.
func TestRoleDefaultsUnchanged(t *testing.T) {
	p, err := runScript(t, newHost(), roleSrc(""))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p.Roles)
	if strings.Contains(string(b), `"files"`) || strings.Contains(string(b), `"ready_timeout_s"`) {
		t.Fatalf("roles JSON %s", b)
	}
	for _, r := range p.Roles {
		if r.Files != nil || r.ReadyTimeoutS != 0 {
			t.Fatalf("role %+v", r)
		}
	}
}
