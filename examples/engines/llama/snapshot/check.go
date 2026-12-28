package snapshot

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Check lists everything in a snapshot file's content that looks like it
// names a machine: an address, a MAC-like id, a private host name, a home
// directory or key material, a secret-looking field that is not
// "redacted", and, with real (the mapping's Real()), any string the
// recording replaced. Empty means clean. It reads the raw JSON, so
// nothing the Go types would drop escapes it.
func Check(b []byte, real []string) ([]string, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	var out []string
	walk("", v, func(path, s string, isKey bool) {
		for _, p := range privatePatterns {
			if m := p.re.FindString(s); m != "" && !p.allowed(m) {
				out = append(out, fmt.Sprintf("%s: %s %q", path, p.what, m))
			}
		}
		for _, r := range real {
			if r == "" {
				continue
			}
			if len(r) < 3 && !strings.EqualFold(s, r) {
				continue
			}
			if strings.Contains(strings.ToLower(s), strings.ToLower(r)) {
				out = append(out, fmt.Sprintf("%s: a replaced name %q", path, r))
			}
		}
	}, func(path, key string, val any) {
		if s, ok := val.(string); ok && s != "" && s != "redacted" && reKey.MatchString(key) {
			out = append(out, fmt.Sprintf("%s: secret-looking field not redacted", path))
		}
	})
	sort.Strings(out)
	return out, nil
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
}

// walk calls str on every string and map key, and kv on every map entry.
func walk(path string, v any, str func(path, s string, isKey bool), kv func(path, key string, val any)) {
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
			kv(p, k, t[k])
			walk(p, t[k], str, kv)
		}
	case []any:
		for i, e := range t {
			walk(fmt.Sprintf("%s[%d]", path, i), e, str, kv)
		}
	case string:
		str(path, t, false)
	}
}
