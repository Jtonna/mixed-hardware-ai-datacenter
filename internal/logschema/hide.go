package logschema

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
)

// Log lines and records name a machine by its id and a launch by its id and
// its outcome. What is sent to the log store holds no network address and no
// command line, also not inside the text of an error. That is kept at the
// points every line passes on its way there: the log handler that copies lines
// for shipping (agent/logship), the record sender (obsrec) and, for lines of
// agents of earlier releases, the relay (logrelay).

// HiddenAddress stands for a network address taken out of a text.
const HiddenAddress = "[address]"

// addrRE is an IPv4 address with or without a port, or a bracketed IPv6
// address with one. The port is required there: a printed list of node ids
// looks the same without it. bareRE finds the other IPv6 addresses.
var addrRE = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b(?::\d+)?|\[[0-9A-Fa-f]*:[0-9A-Fa-f:.]*(?:%\w+)?\]:\d+`)

// bareRE is a word with two colons or more: an IPv6 address without a port,
// as the caller of a request is logged, or a node id, a time of day, a name
// of a program's code. hideBare tells them apart.
var bareRE = regexp.MustCompile(`\w*:\w*:[\w:.]*(?:%[\w.]+)?`)

// hideBare is HiddenAddress when word is an IPv6 address, also with the
// punctuation of its sentence behind it; any other word stays. One without a
// digit is a word of prose or code ("a::b").
func hideBare(word string) string {
	if !strings.ContainsAny(word, "0123456789") {
		return word
	}
	for end := len(word); end > 0; end-- {
		if _, err := netip.ParseAddr(word[:end]); err == nil {
			return HiddenAddress + word[end:]
		}
		if c := word[end-1]; c != ':' && c != '.' {
			break
		}
	}
	return word
}

// Texts that can quote a whole command line, with its environment, from here
// to their end: the message of a launch whose program could not be started
// (agent/launch), and the error of the command that starts a unit
// (osx.ExecCommander, with the arguments of runner.StartArgs).
const (
	startFailed = "could not start"
	unitCommand = "systemd-run"
)

// HideDetail is s without network addresses and without the command lines
// named above. The full text stays in the launch's state and in the answer to
// the request, which are not log records.
func HideDetail(s string) string {
	if i := strings.Index(s, startFailed+": "); i >= 0 {
		s = s[:i+len(startFailed)] + " (the text is in the launch's state)"
	}
	if i := strings.Index(s, unitCommand+" --"); i >= 0 {
		s = s[:i+len(unitCommand)] + " (the command is left out)"
	}
	if strings.Count(s, ".") >= 3 || strings.Contains(s, "]:") {
		s = addrRE.ReplaceAllString(s, HiddenAddress)
	}
	if strings.Count(s, ":") >= 2 {
		s = bareRE.ReplaceAllStringFunc(s, hideBare)
	}
	return s
}

// launchStarted begins the line of an agent of an earlier release that ends
// with the launch's command line.
const launchStarted = "launch started "

// HideLine is line, one JSON object of an agent's own log as it is pushed,
// with HideDetail applied to each of its texts and without the command that
// agents of earlier releases put on their "launch started" line. A line with
// nothing to hide is returned as it is; one that is not a JSON object is
// treated as text.
func HideLine(line string) string {
	if !strings.Contains(line, launchStarted) && HideDetail(line) == line {
		return line
	}
	d := json.NewDecoder(strings.NewReader(line))
	d.UseNumber()
	var rec map[string]any
	if d.Decode(&rec) != nil || rec == nil {
		return HideDetail(line)
	}
	changed := false
	for k, v := range rec {
		s, ok := v.(string)
		if !ok {
			continue
		}
		t := s
		if strings.HasPrefix(t, launchStarted) {
			t, _, _ = strings.Cut(t, " command=") // its last value
		}
		if t = HideDetail(t); t != s {
			rec[k], changed = t, true
		}
	}
	if !changed {
		return line
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return HideDetail(line)
	}
	return string(b)
}

// HideHandler is inner with HideDetail applied to the message and to every
// value of a record. A value that holds nothing to hide is passed on as it is.
func HideHandler(inner slog.Handler) slog.Handler { return hideHandler{inner} }

type hideHandler struct{ inner slog.Handler }

func (h hideHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h hideHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, HideDetail(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(hideAttr(a))
		return true
	})
	return h.inner.Handle(ctx, out)
}

func (h hideHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = hideAttr(a)
	}
	return hideHandler{h.inner.WithAttrs(out)}
}

func (h hideHandler) WithGroup(name string) slog.Handler {
	return hideHandler{h.inner.WithGroup(name)}
}

func hideAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString, slog.KindAny:
		s := v.String()
		if t := HideDetail(s); t != s {
			return slog.String(a.Key, t)
		}
	case slog.KindGroup:
		g := v.Group()
		out := make([]slog.Attr, len(g))
		for i, x := range g {
			out[i] = hideAttr(x)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	}
	return a
}
