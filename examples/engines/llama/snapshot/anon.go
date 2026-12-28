package snapshot

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
)

// The anonymizer replaces, in every string and every map key of a
// recording: node ids, host names and addresses with stable generic names
// (node-a, node-b, ... in a fixed order: priority, then id), other
// addresses with addr-N, MAC-like ids with mac-N, host names of URLs with
// host-N, absolute paths outside the model root with path-N, and the value
// of every secret-looking field with "redacted". A machine name inside a
// longer string (a profile name, a model file name, a message) is replaced
// too. Every replacement is written to the mapping.

var (
	reMAC  = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
	reIPv4 = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6 = regexp.MustCompile(`(?i)(?:\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|(?:\b[0-9a-f]{1,4})?(?::[0-9a-f]{1,4})*::(?:[0-9a-f]{1,4}\b(?::[0-9a-f]{1,4}\b)*)?)`)
	reURL  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://([^/:\s"'?#\[\]]+)`)
	rePath = regexp.MustCompile(`(?:^|[\s"'=(,])((?:[A-Za-z]:[\\/]|/)[^\s"'<>|,;()]*)`)
	reKey  = regexp.MustCompile(`(?i)(api_?key|token|secret|password|passphrase|private_?key|bearer)`)
)

// keptPathPrefixes are absolute paths that name no machine: API routes.
var keptPathPrefixes = []string{"/api/", "/v1/", "/ui/", "/upstream/"}

type anonymizer struct {
	modelsRoot string
	real       []string          // replaced machine names, longest first
	gen        map[string]string // lower-case real name or address -> generic
	mapping    map[string]string // generic -> real
	counts     map[string]int    // per prefix: addr, mac, host, path
}

// rawNode is a node as the status lists it, before anonymization.
type rawNode struct {
	ID, Hostname, Addr string
	Priority           int
}

func addrHost(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return strings.Trim(addr, "[]")
}

// newAnonymizer names the nodes node-a, node-b, ... by priority, then id.
func newAnonymizer(nodes []rawNode, modelsRoot string) *anonymizer {
	a := &anonymizer{modelsRoot: strings.TrimSuffix(modelsRoot, "/"), gen: map[string]string{}, mapping: map[string]string{}, counts: map[string]int{}}
	ns := append([]rawNode(nil), nodes...)
	sort.SliceStable(ns, func(i, j int) bool {
		if ns[i].Priority != ns[j].Priority {
			return ns[i].Priority < ns[j].Priority
		}
		return ns[i].ID < ns[j].ID
	})
	for i, n := range ns {
		g := "node-" + letters(i)
		for _, r := range []string{n.ID, n.Hostname, addrHost(n.Addr)} {
			if r == "" || a.gen[strings.ToLower(r)] != "" {
				continue
			}
			a.gen[strings.ToLower(r)] = g
			a.add(g, r)
		}
	}
	sort.Slice(a.real, func(i, j int) bool {
		if len(a.real[i]) != len(a.real[j]) {
			return len(a.real[i]) > len(a.real[j])
		}
		return a.real[i] < a.real[j]
	})
	return a
}

// add records that g replaced r (several reals may share one generic name:
// a node's id, host name and address).
func (a *anonymizer) add(g, r string) {
	key := g
	for i := 2; a.mapping[key] != "" && a.mapping[key] != r; i++ {
		key = fmt.Sprintf("%s#%d", g, i)
	}
	a.mapping[key] = r
	a.real = append(a.real, r)
}

// letters is 0 -> a, 25 -> z, 26 -> aa.
func letters(i int) string {
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('a'+(i-1)%26)) + s
	}
	return s
}

// fresh is a new generic name for r under prefix (addr-1, mac-1, ...),
// the same one every time r comes back.
func (a *anonymizer) fresh(prefix, r string) string {
	if g := a.gen[strings.ToLower(r)]; g != "" {
		return g
	}
	a.counts[prefix]++
	g := fmt.Sprintf("%s-%d", prefix, a.counts[prefix])
	a.gen[strings.ToLower(r)] = g
	a.mapping[g] = r
	return g
}

// value anonymizes a decoded JSON value (keys of maps included).
func (a *anonymizer) value(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys) // a fixed order: the same counters every time
		for _, k := range keys {
			val := t[k]
			if s, ok := val.(string); ok && s != "" && reKey.MatchString(k) {
				val = "redacted"
			}
			if k == "match" {
				val = a.patterns(val)
			}
			out[a.str(k)] = a.value(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = a.value(e)
		}
		return out
	case string:
		return a.str(t)
	}
	return v
}

// patterns replaces every string of a tier's match (host name globs such
// as "kitchen-*" name machines without being one) with pattern-N.
func (a *anonymizer) patterns(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		e := m[k]
		if s, ok := e.(string); ok && s != "" {
			e = a.fresh("pattern", s)
		}
		out[k] = e
	}
	return out
}

// str anonymizes one string. Replacements go through placeholders so a
// later rule never rewrites a generic name an earlier one put in.
func (a *anonymizer) str(s string) string {
	var held []string
	hold := func(g string) string {
		held = append(held, g)
		return fmt.Sprintf("\x00%d\x00", len(held)-1)
	}
	s = reMAC.ReplaceAllStringFunc(s, func(m string) string { return hold(a.fresh("mac", m)) })
	s = reURL.ReplaceAllStringFunc(s, func(m string) string {
		sub := reURL.FindStringSubmatchIndex(m)
		host := m[sub[2]:sub[3]]
		if keepHost(host) || a.gen[strings.ToLower(host)] != "" || reIPv4.MatchString(host) {
			return m
		}
		return m[:sub[2]] + hold(a.fresh("host", host))
	})
	s = reIPv4.ReplaceAllStringFunc(s, func(m string) string {
		if m == "127.0.0.1" || m == "0.0.0.0" {
			return m
		}
		return hold(a.fresh("addr", m))
	})
	s = reIPv6.ReplaceAllStringFunc(s, func(m string) string {
		if !strings.Contains(m, "::") && strings.Count(m, ":") < 7 || m == "::" || m == "::1" {
			return m
		}
		return hold(a.fresh("addr", m))
	})
	s = rePath.ReplaceAllStringFunc(s, func(m string) string {
		sub := rePath.FindStringSubmatchIndex(m)
		p := m[sub[2]:sub[3]]
		if a.keepPath(p) {
			return m
		}
		return m[:sub[2]] + hold(a.fresh("path", p))
	})
	for _, r := range a.real {
		g := a.gen[strings.ToLower(r)]
		if len(r) < 3 {
			if strings.EqualFold(s, r) {
				s = hold(g)
			}
			continue
		}
		s = replaceFold(s, r, func() string { return hold(g) })
	}
	for i, g := range held {
		s = strings.Replace(s, fmt.Sprintf("\x00%d\x00", i), g, 1)
	}
	return s
}

func keepHost(h string) bool {
	h = strings.ToLower(h)
	return h == "localhost" || h == "example.com" || h == "example.org" || h == "example.invalid" || strings.HasSuffix(h, ".example") || strings.HasSuffix(h, ".invalid")
}

// keepPath: a path under the model root, an API route, or a path of one
// segment ("/health") names no machine.
func (a *anonymizer) keepPath(p string) bool {
	if len(p) > 1 && p[1] == ':' {
		return false // a drive path: always somebody's machine
	}
	if a.modelsRoot != "" && (p == a.modelsRoot || strings.HasPrefix(p, a.modelsRoot+"/")) {
		return true
	}
	for _, k := range keptPathPrefixes {
		if strings.HasPrefix(p, k) {
			return true
		}
	}
	return strings.Count(strings.TrimSuffix(p, "/"), "/") < 2
}

// replaceFold replaces every case-insensitive occurrence of old in s.
func replaceFold(s, old string, with func() string) string {
	lo, lold := strings.ToLower(s), strings.ToLower(old)
	if len(lo) != len(s) { // a case change changed the length: exact only
		return strings.ReplaceAll(s, old, with())
	}
	var b strings.Builder
	for {
		i := strings.Index(lo, lold)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(with())
		s, lo = s[i+len(old):], lo[i+len(old):]
	}
}
