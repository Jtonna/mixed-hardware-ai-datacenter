package script

import "testing"

// Plan.MainFile: the largest file the plan names, by name on a tie, written
// as a profile's model is; a file only looked at with files.stat is not one.
func TestPlanMainFile(t *testing.T) {
	host := &bytesHost{fakeHost: newHost(), bytes: map[string]int64{
		"folder-a/file-a.gguf": 20, "./folder-a//file-c.gguf": 30, "file-b.gguf": 20, "file-d.gguf": 5, "huge.gguf": 99, "empty.gguf": 0}}
	for _, c := range []struct{ body, want string }{
		{``, ""},
		{`    files.stat("huge.gguf")`, ""},
		{`    files.path("empty.gguf")`, "empty.gguf"},
		{`    files.path("folder-a/file-a.gguf")`, "folder-a/file-a.gguf"},
		{"    files.path(\"file-d.gguf\")\n    files.path(\"folder-a/file-a.gguf\")\n    files.stat(\"huge.gguf\")", "folder-a/file-a.gguf"},
		{"    files.path(\"folder-a/file-a.gguf\")\n    files.path(\"file-b.gguf\")", "file-b.gguf"},
		{"    files.path(\"file-b.gguf\")\n    files.path(\"./folder-a//file-c.gguf\")", "folder-a/file-c.gguf"},
	} {
		p, err := runScript(t, host, "def plan(req, fleet):\n"+c.body+`
    return plan([role("n1", engine("llama"), program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`)
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if p.MainFile != c.want {
			t.Errorf("%s: %q, want %q", c.body, p.MainFile, c.want)
		}
	}
}
