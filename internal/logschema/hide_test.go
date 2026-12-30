package logschema

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestHideDetail(t *testing.T) {
	for in, want := range map[string]string{
		"dial tcp 192.0.2.7:50052: refused":                      "dial tcp [address]: refused",
		`Post "http://192.0.2.7:9000/launch": timeout`:           `Post "http://[address]/launch": timeout`,
		"dial tcp [2001:db8::7]:50052: refused":                  "dial tcp [address]: refused",
		"start_failed: could not start: run --name x: exit 1":    "start_failed: could not start (the text is in the launch's state)",
		"nodes [02:00:00:00:00:01 02:00:00:00:00:02] of 1.12.3.": "nodes [02:00:00:00:00:01 02:00:00:00:00:02] of 1.12.3.",
		"[02:00:00:00:00:01]":                                    "[02:00:00:00:00:01]",
		"nothing to hide":                                        "nothing to hide",
		"":                                                       "",
	} {
		if got := HideDetail(in); got != want {
			t.Errorf("HideDetail(%q) = %q, want %q", in, got, want)
		}
	}
}

// The handler looks into the message, strings, errors, lists, groups and
// attributes set beforehand, and passes everything else on.
func TestHideHandler(t *testing.T) {
	var b bytes.Buffer
	l := slog.New(HideHandler(slog.NewTextHandler(&b, nil))).With("at", "192.0.2.1:1")
	l.Info("to 192.0.2.2", "err", errors.New("dial 192.0.2.3:3"), "list", []string{"192.0.2.4:4"},
		slog.Group("g", "x", "192.0.2.5"), "n", 7, "node", "02:00:00:00:00:01")
	l.WithGroup("w").Info("second", "y", "192.0.2.6:6")
	out := b.String()
	if strings.Contains(out, "192.0.2.") || strings.Count(out, HiddenAddress) != 7 {
		t.Errorf("addresses left or lost:\n%s", out)
	}
	for _, s := range []string{"n=7", "node=02:00:00:00:00:01", "g.x=", "w.y="} {
		if !strings.Contains(out, s) {
			t.Errorf("%q is missing:\n%s", s, out)
		}
	}
}
