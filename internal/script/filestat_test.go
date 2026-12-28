package script

import (
	"slices"
	"strings"
	"testing"
)

// files.path's file has .size_bytes (exact) beside .size_mib (rounded up);
// files.stat gives a frozen struct with .size_bytes, or None for a file the
// catalog does not have, and never adds the file to the plan's files.
func TestFilesStat(t *testing.T) {
	byteHost := &bytesHost{fakeHost: newHost(), bytes: map[string]int64{"models/odd.gguf": 3<<20 + 5, "models/qwen-00002-of-00002.gguf": 7}}
	p, err := runScript(t, byteHost, `
def plan(req, fleet):
    m = files.path("models/odd.gguf")
    if m.size_bytes != 3145733 or m.size_mib != 4:
        fail("path %d %d" % (m.size_bytes, m.size_mib))
    s = files.stat("models/qwen-00002-of-00002.gguf")
    if s == None or s.size_bytes != 7 or type(s) != "struct":
        fail("stat %r" % s)
    if files.stat("models/none.gguf") != None:
        fail("a missing file is not None")
    return plan([role("n1", engine("llama"), program = "server", serves = True, args = ["--port", PORT, "-m", m])], api = "chat")
`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Files, []string{"models/odd.gguf"}) {
		t.Fatalf("files %v: a stat'ed file joined the plan's files", p.Files)
	}
	_, err = runScript(t, byteHost, `
def plan(req, fleet):
    s = files.stat("models/odd.gguf")
    s.size_bytes = 1
    return plan([], api = "chat")
`)
	if err == nil || !strings.Contains(err.Error(), "size_bytes") {
		t.Fatalf("a stat struct is not frozen: %v", err)
	}
	for _, bad := range []string{`""`, `"a{b}"`, `"x\x00"`} {
		_, err := runScript(t, byteHost, "def plan(req, fleet):\n    files.stat("+bad+")\n    return plan([], api = \"chat\")\n")
		wantErr(t, err, KindInvalid, "files.stat: bad file name")
	}
	_, err = runScript(t, byteHost, `
def plan(req, fleet):
    for i in range(1025):
        files.stat("models/f%d" % i)
    return plan([], api = "chat")
`)
	wantErr(t, err, KindInvalid, "files.stat: more than 1024 calls in one run")
	if _, err := runScript(t, byteHost, `
def plan(req, fleet):
    for i in range(1024):
        files.stat("models/f%d" % i)
    return plan([role("n1", engine("llama"), program = "server", serves = True, args = ["--port", PORT])], api = "chat")
`); err != nil {
		t.Fatalf("1024 calls refused: %v", err)
	}
}

// bytesHost is fakeHost with some files' sizes in bytes.
type bytesHost struct {
	*fakeHost
	bytes map[string]int64
}

func (h *bytesHost) FileSize(rel string) (int64, bool) {
	if n, ok := h.bytes[rel]; ok {
		return n, true
	}
	return h.fakeHost.FileSize(rel)
}
