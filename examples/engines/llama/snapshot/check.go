package snapshot

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Check lists everything in a snapshot file's content that looks like it
// names a machine or holds a secret: an address, a MAC-like id, a private
// host name, a host of a UNC path or of host:port, a URL user and
// password, an e-mail address, a home directory, key material or a key
// prefix (sk-, hf_, ghp_ ...), anything under a secret-looking field that
// is not "redacted", the argument of a secret-looking flag that is not, a
// host name of a word and 8 hex digits, anything but a generic name in a
// field that names nodes (force_nodes, hostname and the like) and the words
// of such a name wherever they appear, and, with real (the mapping's
// Real()), any string the recording replaced, the words of the nodes' names
// among them. Empty means clean. It reads the raw JSON, so nothing the Go
// types would drop escapes it. It cannot read free text for meaning: a
// recording must still be read before it is committed.
func Check(b []byte, real []string) ([]string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	var out []string
	var left []word // the words of node names still there
	nodeNames("", v, func(path, name string) {
		if !reAlnum.MatchString(reGeneric.ReplaceAllString(name, "")) {
			return
		}
		out = append(out, fmt.Sprintf("%s: a node name %q", path, name))
		for _, w := range hostWords(name) {
			left = append(left, newWord(w))
		}
	})
	known := make([]word, len(real))
	for i, r := range real {
		known[i] = newWord(r)
	}
	walk("", v, func(path, s string, isKey bool) {
		for _, p := range privatePatterns {
			for _, m := range p.re.FindAllString(s, -1) {
				if m != "" && !p.allowed(m) {
					out = append(out, fmt.Sprintf("%s: %s %q", path, p.what, m))
				}
			}
		}
		for _, w := range left {
			if len(w.spans(s)) > 0 {
				out = append(out, fmt.Sprintf("%s: a word of a node name %q", path, w.text))
			}
		}
		for i, r := range real {
			if r == "" || len(r) < 3 && !strings.EqualFold(s, r) {
				continue
			}
			if m := known[i].spans(s); len(m) > 0 {
				out = append(out, fmt.Sprintf("%s: a replaced name %q", path, s[m[0][0]:m[0][1]]))
			}
		}
	})
	secrets("", v, false, &out)
	sort.Strings(out)
	return slices.Compact(out), nil
}

var reRedactedKey = regexp.MustCompile(`^redacted-\d+$`)

// secrets lists what is not "redacted" under a secret-looking key (under),
// after a secret-looking flag in a list, and as the value of one in a
// string.
func secrets(path string, v any, under bool, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := path + "." + k
			if under && !reRedactedKey.MatchString(k) {
				*out = append(*out, fmt.Sprintf("%s: a key under a secret-looking field not redacted", p))
			}
			secrets(p, t[k], under || reKey.MatchString(k), out)
		}
	case []any:
		for i, e := range t {
			p := fmt.Sprintf("%s[%d]", path, i)
			if s, ok := e.(string); ok && i > 0 && s != "" && s != "redacted" {
				if prev, ok := t[i-1].(string); ok && reSecretFlag.MatchString(prev) {
					*out = append(*out, fmt.Sprintf("%s: the argument of %s not redacted", p, prev))
				}
			}
			secrets(p, e, under, out)
		}
	case string:
		if under && t != "" && t != "redacted" {
			*out = append(*out, fmt.Sprintf("%s: secret-looking field not redacted", path))
		}
		for _, m := range reFlagValue.FindAllStringSubmatch(t, -1) {
			if reSecretFlag.MatchString(m[2]) && m[4] != "redacted" {
				*out = append(*out, fmt.Sprintf("%s: the value of %s not redacted", path, m[2]))
			}
		}
	}
}

type pattern struct {
	what    string
	re      *regexp.Regexp
	allowed func(string) bool
}

func never(string) bool { return false }

var privatePatterns = []pattern{
	{"an address", reIPv4, func(m string) bool { return m == "127.0.0.1" || m == "0.0.0.0" }},
	{"an address", reIPv6, func(m string) bool {
		return (!strings.Contains(m, "::") && strings.Count(m, ":") < 7) || m == "::" || m == "::1"
	}},
	{"a MAC-like id", reMAC, never},
	{"a private host name", regexp.MustCompile(`(?i)\b[a-z0-9-]+\.(?:local|lan|home|internal|corp|localdomain|home\.arpa)\b`), never},
	{"a home directory", regexp.MustCompile(`(?i)(?:/home/|/Users/|/root/|[a-z]:\\users\\|[a-z]:/users/)`), never},
	{"key material", regexp.MustCompile(`(?:-----BEGIN|ssh-(?:rsa|ed25519|dss) |ecdsa-sha2-)`), never},
	{"a drive path", regexp.MustCompile(`(?i)\b[a-z]:\\[^\s"]+`), never},
	{"a MAC-like id", reMACDots, never},
	{"a MAC-like id", reMACBare, func(m string) bool { return !macLike(m) }},
	{"a URL user and password", regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^/\s"'@]+@`), never},
	{"a UNC host", reUNC, func(m string) bool { return genericHost(reUNC.FindStringSubmatch(m)[1]) }},
	{"an e-mail address", reEmail, never},
	{"a host and port", reHostPort, func(m string) bool {
		sub := reHostPort.FindStringSubmatch(m)
		return genericHost(sub[1]) || hostPortFile(sub[1], sub[3])
	}},
	{"a key prefix", reKeyPrefix, never},
	{"a host name", reNameHex, func(m string) bool { return !nameHex(m) }},
}

// walk calls str on every string and map key.
func walk(path string, v any, str func(path, s string, isKey bool)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := path + "." + k
			str(p, k, true)
			walk(p, t[k], str)
		}
	case []any:
		for i, e := range t {
			walk(fmt.Sprintf("%s[%d]", path, i), e, str)
		}
	case string:
		str(path, t, false)
	}
}
