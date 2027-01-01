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
		"systemd-run --unit=x -- /p --tag y: exit status 1: no":  "systemd-run (the command is left out)",
		"nothing to hide":                                        "nothing to hide",
		// IPv6 without brackets and port
		"2001:db8::7":                                "[address]",
		"caller 2001:db8::7: refused":                "caller [address]: refused",
		"from 2001:db8:0:1:2:3:4:5.":                 "from [address].",
		"fe80::1%eth0 and ::1":                       "[address] and [address]",
		"node [2001:db8::7] left":                    "node [[address]] left",
		`{"caller":"2001:db8::7","n":1}`:             `{"caller":"[address]","n":1}`,
		"02:00:00:00:00:01 at 12:34:56, std::vector": "02:00:00:00:00:01 at 12:34:56, std::vector",
		"instance in-1-2: a: b:: c":                  "instance in-1-2: a: b:: c",
		"":                                           "",
	} {
		got := HideDetail(in)
		if got != want {
			t.Errorf("HideDetail(%q) = %q, want %q", in, got, want)
		}
		if again := HideDetail(got); again != got {
			t.Errorf("filtered twice: %q, want %q", again, got)
		}
	}
}

// The two lines that log an address alone, as the API and the pool write them.
func TestHideHandlerBareIPv6(t *testing.T) {
	var b bytes.Buffer
	l := slog.New(HideHandler(slog.NewTextHandler(&b, nil)))
	l.Warn("deprecated model alias used", "alias", "a", "profile", "p", "caller", "2001:db8::7")
	l.Warn("agent registration refused", "id", "02:00:00:00:00:01", "name", "node-a", "addr", "2001:db8::8", "reason", "r", "message", "m")
	out := b.String()
	if strings.Contains(out, "2001:db8") || strings.Count(out, HiddenAddress) != 2 || !strings.Contains(out, "id=02:00:00:00:00:01") {
		t.Errorf("an address is left, or an id is gone:\n%s", out)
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

func TestHideLine(t *testing.T) {
	for in, want := range map[string]string{
		`{"_msg":"registered","n":1796918533000001}`:                                                  `{"_msg":"registered","n":1796918533000001}`,
		`{"_msg":"launch started launch_id=ln-1 port=5 command=\"/p --tag y\"","n":1796918533000001}`: `{"_msg":"launch started launch_id=ln-1 port=5","n":1796918533000001}`,
		`{"_msg":"launch started launch_id=ln-1 role=worker command=/p"}`:                             `{"_msg":"launch started launch_id=ln-1 role=worker"}`,
		`{"_msg":"launch start failed err=\"systemd-run --unit=x -- /p --tag y\"","level":"error"}`:   `{"_msg":"launch start failed err=\"systemd-run (the command is left out)","level":"error"}`,
		`{"_msg":"x","err":"dial tcp 192.0.2.7:50052"}`:                                               `{"_msg":"x","err":"dial tcp [address]"}`,
		`plain 192.0.2.7`: `plain [address]`,
	} {
		if got := HideLine(in); got != want {
			t.Errorf("HideLine(%s)\n got %s\nwant %s", in, got, want)
		}
	}
}
