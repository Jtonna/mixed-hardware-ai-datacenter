package logrelay

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

const testSecret = "Fi7Y3HQmjvYAPiZHr2hH987XfRWwcneM"

func secretMask() func(string) string {
	return func(s string) string { return strings.ReplaceAll(s, testSecret, "{key:w1}") }
}

// A node's lines are stored masked, plain or gzip; client lines and a
// relay without a mask in force are passed through as they are.
func TestMaskedNodeLines(t *testing.T) {
	var mask func(string) string
	g := newRig(t, func(o *Options) { o.Mask = func() func(string) string { return mask } })
	line := `{"_msg":"launch start failed","err":"systemd-run --setenv=PEER_KEY=` + testSecret + ` serve: exec format error"}` + "\n"
	want := strings.ReplaceAll(line, testSecret, "{key:w1}")

	// No mask in force: streamed as it is.
	if a := g.push(node1, "s1", "source=agent", line); a.status != http.StatusNoContent {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if s := g.stored()[0]; string(s.body) != line {
		t.Fatalf("unmasked pass-through changed the body: %q", s.body)
	}
	mask = secretMask()
	for i, q := range []string{"source=agent", "source=journal", "source=launch&launch_id=ln-1-7-12"} {
		if a := g.push(node1, "s1", q, lines+line); a.status != http.StatusNoContent {
			t.Fatalf("%s: %d %s", q, a.status, a.body)
		}
		if s := g.stored()[1+i]; string(s.body) != lines+want || s.enc != "" {
			t.Fatalf("%s: stored %q (enc %q)", q, s.body, s.enc)
		}
	}
	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	zw.Write([]byte(line + line))
	zw.Close()
	if a := g.send("POST", nodePath(node1, "source=agent"), &zb, agentproto.HeaderAgentStartID, "s1", "Content-Encoding", "gzip"); a.status != http.StatusNoContent {
		t.Fatalf("gzip: %d %s", a.status, a.body)
	}
	if s := g.stored()[4]; string(s.body) != want+want || s.enc != "" {
		t.Fatalf("gzip stored %q (enc %q)", s.body, s.enc)
	}
	// A gzip body that is not gzip: refused, nothing unmasked stored.
	n := len(g.stored())
	if a := g.send("POST", nodePath(node1, "source=agent"), strings.NewReader(line), agentproto.HeaderAgentStartID, "s1", "Content-Encoding", "gzip"); a.status != http.StatusBadRequest {
		t.Fatalf("bad gzip: %d %s", a.status, a.body)
	}
	for _, s := range g.stored()[n:] {
		if bytes.Contains(s.body, []byte(testSecret)) {
			t.Fatalf("bad gzip stored the key: %q", s.body)
		}
	}
}

// The masking reader holds a line until its newline, so a key split
// between two reads of the body is masked whole; the last line without a
// newline is masked at the end; an overlong line is too large.
func TestMaskBodySplitKey(t *testing.T) {
	text := "a " + testSecret + " b\n" + "c " + testSecret
	for _, src := range []io.Reader{iotest.OneByteReader(strings.NewReader(text)), iotest.HalfReader(strings.NewReader(text))} {
		lb := &limitBody{src: src, max: MaxBodyBytes}
		got, err := io.ReadAll(newMaskBody(lb, false, secretMask()))
		if err != nil || string(got) != "a {key:w1} b\nc {key:w1}" {
			t.Fatalf("%q %v", got, err)
		}
	}
	lb := &limitBody{src: strings.NewReader(strings.Repeat("x", MaxMaskedLineBytes+1)), max: 2 * MaxMaskedLineBytes}
	if _, err := io.ReadAll(newMaskBody(lb, false, secretMask())); err != errTooLarge || !lb.tooLarge.Load() {
		t.Fatalf("overlong line: %v", err)
	}
}
