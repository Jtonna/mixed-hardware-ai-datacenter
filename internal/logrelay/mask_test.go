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
	if a := g.push(node1, "s1", "source=launch&launch_id=ln-1-7-12", line); a.status != http.StatusNoContent {
		t.Fatalf("%d %s", a.status, a.body)
	}
	if s := g.stored()[0]; string(s.body) != line {
		t.Fatalf("unmasked pass-through changed the body: %q", s.body)
	}
	mask = secretMask()
	for i, q := range []string{"source=journal", "source=launch&launch_id=ln-1-7-12", "source=launch&launch_id=ln-1-7-12"} {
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
	if a := g.send("POST", nodePath(node1, "source=launch&launch_id=ln-1-7-12"), &zb, agentproto.HeaderAgentStartID, "s1", "Content-Encoding", "gzip"); a.status != http.StatusNoContent {
		t.Fatalf("gzip: %d %s", a.status, a.body)
	}
	if s := g.stored()[4]; string(s.body) != want+want || s.enc != "" {
		t.Fatalf("gzip stored %q (enc %q)", s.body, s.enc)
	}
	// A gzip body that is not gzip: refused, nothing unmasked stored.
	n := len(g.stored())
	if a := g.send("POST", nodePath(node1, "source=launch&launch_id=ln-1-7-12"), strings.NewReader(line), agentproto.HeaderAgentStartID, "s1", "Content-Encoding", "gzip"); a.status != http.StatusBadRequest {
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

// An agent of an earlier release sends commands, start errors and addresses in
// its own log: they are taken out here, plain or gzip, with or without a mask.
// Lines with nothing to hide are stored byte for byte.
func TestAgentLinesOfEarlierReleases(t *testing.T) {
	const arg = "planted-argument-7f3a"
	old := `{"_msg":"launch started launch_id=ln-1 role=engine port=50100 command=\"bin/server --tag ` + arg + `\"","level":"info"}` + "\n" +
		`{"_msg":"launch start failed launch_id=ln-1 err=\"systemd-run --unit=x --setenv=A=` + arg + ` -- bin/server: exit status 1\"","level":"error"}` + "\n" +
		`{"_msg":"launch exited launch_id=ln-1 message=\"could not start: systemd-run --unit=x -- bin/server ` + arg + `\"","level":"info"}` + "\n" +
		`{"_msg":"x err=\"dial tcp 192.0.2.7:50052: refused\" key=` + testSecret + `","level":"warn"}` // no newline at the end
	var mask func(string) string
	g := newRig(t, func(o *Options) { o.Mask = func() func(string) string { return mask } })
	for i, m := range []func(string) string{nil, secretMask()} {
		mask = m
		var zb bytes.Buffer
		zw := gzip.NewWriter(&zb)
		zw.Write([]byte(lines + old))
		zw.Close()
		if a := g.push(node1, "s1", "source=agent", lines+old); a.status != http.StatusNoContent {
			t.Fatalf("%d %s", a.status, a.body)
		}
		if a := g.send("POST", nodePath(node1, "source=agent"), &zb, agentproto.HeaderAgentStartID, "s1", "Content-Encoding", "gzip"); a.status != http.StatusNoContent {
			t.Fatalf("gzip: %d %s", a.status, a.body)
		}
		for _, s := range g.stored()[2*i:] {
			got := string(s.body)
			if strings.Contains(got, arg) || strings.Contains(got, "192.0.2.") || strings.Contains(got, testSecret) != (m == nil) {
				t.Errorf("mask %v: stored %s", m != nil, got)
			}
			if !strings.HasPrefix(got, lines) || strings.Count(got, "launch_id=ln-1") != 3 || strings.Count(got, "\n") != strings.Count(lines, "\n")+3 {
				t.Errorf("the lines themselves must stay: %s", got)
			}
		}
	}
}
