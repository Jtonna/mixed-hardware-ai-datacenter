package snapshot

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The anonymizer replaces, in every string and every map key of a
// recording: node ids, host names and addresses with stable generic names
// (node-a, node-b, ... in a fixed order: priority, then id), other
// addresses with addr-N, MAC-like ids (colon, dash, dotted or 12 bare hex
// digits) with mac-N, host names of URLs, of UNC paths and of host:port
// with host-N, e-mail addresses with email-N, absolute paths outside the
// model root with path-N, the model root with /models, and the words of
// --redact with name-N. A machine name inside a longer string (a profile
// name, a benchmark name, a model file name, a message) is replaced too, and
// so is each word of it that is no common word (names.go): a word of one
// node becomes that node's name, a word several nodes share name-N. The
// nodes are those of the status, removed agents included, and those only
// the configuration names (force_nodes, no_auto_nodes and the like); a node
// has one generic name everywhere. Every replacement is written to the
// mapping.
//
// Secrets become "redacted" and are not written to the mapping: everything
// under a secret-looking key (strings in lists and maps too; keys of a map
// there become redacted-N), the argument after a secret-looking flag and
// the value of --flag=value, the user and password of a URL (dropped), and
// any string with a common key prefix (sk-, hf_, ghp_ and the like).

var (
	reMAC     = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
	reMACDots = regexp.MustCompile(`(?i)\b[0-9a-f]{4}\.[0-9a-f]{4}\.[0-9a-f]{4}\b`)
	reMACBare = regexp.MustCompile(`(?i)\b[0-9a-f]{12}\b`) // a MAC only with a letter in it (macLike)
	reIPv4    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	reIPv6    = regexp.MustCompile(`(?i)(?:\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|(?:\b[0-9a-f]{1,4})?(?::[0-9a-f]{1,4})*::(?:[0-9a-f]{1,4}\b(?::[0-9a-f]{1,4}\b)*)?)`)
	// reURL: scheme, optional user[:password]@, host.
	reURL      = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s"'@]*@)?([^/:\s"'?#\[\]@]+)`)
	reUNC      = regexp.MustCompile(`\\\\([A-Za-z0-9._$-]+)\\`)
	reEmail    = regexp.MustCompile(`(?i)\b[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)*`)
	reHostPort = regexp.MustCompile(`(?i)\b([a-z][a-z0-9-]*(?:\.[a-z0-9-]+)*):(\d{2,5})(:\d+)?\b`)
	rePath     = regexp.MustCompile(`(?:^|[\s"'=(,])((?:[A-Za-z]:[\\/]|/)[^\s"'<>|,;()]*)`)
	reKey      = regexp.MustCompile(`(?i)(api[_-]?key|token|secret|password|passwd|passphrase|private[_-]?key|bearer|credential)`)
	// reKeyPrefix: the common prefixes of API keys and tokens.
	reKeyPrefix = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|hf_[A-Za-z0-9]{8,}|gh[pousr]_[A-Za-z0-9]{8,}|github_pat_[A-Za-z0-9_]{8,}|xox[abpr]-[A-Za-z0-9-]{8,}|AKIA[0-9A-Z]{12,})`)
	// reSecretFlag is a flag whose last word names a secret (--api-key,
	// --hf-token, --ssl-key-file), not one that counts tokens (--max-tokens).
	reSecretFlag = regexp.MustCompile(`(?i)^--?(?:[a-z0-9]+[-_])*(?:api[-_]?key|key|token|secret|password|passwd|passphrase|bearer|credentials?)(?:[-_]file)?$`)
	// reFlagValue is --flag=value or "--flag value" inside one string.
	reFlagValue = regexp.MustCompile(`(?i)(^|[\s"'])(--?[a-z0-9][a-z0-9_.-]*)(=|\s+)([^\s"']+)`)
)

// sourceExt: name.ext:12 is a file position, not host:port.
var sourceExt = []string{".go", ".star", ".py", ".sh", ".json", ".yaml", ".yml", ".md", ".txt", ".c", ".cpp", ".h"}

// macLike: 12 bare hex digits are a MAC only with a letter among them (a
// 12-digit number is not).
func macLike(m string) bool { return strings.ContainsAny(strings.ToLower(m), "abcdef") }

// genericHost: a name the anonymizer itself writes, or one that names no
// machine.
func genericHost(h string) bool {
	l := strings.ToLower(h)
	for _, p := range []string{"node-", "host-", "addr-", "path-", "mac-", "email-", "name-", "pattern-"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return keepHost(h)
}

// hostPortFile: host:port followed by :col, or a host that is a file name,
// is a file position (profile.star:12:5, place.go:229).
func hostPortFile(host, rest string) bool {
	if rest != "" {
		return true
	}
	l := strings.ToLower(host)
	for _, e := range sourceExt {
		if strings.HasSuffix(l, e) {
			return true
		}
	}
	return false
}

// keptPathPrefixes are absolute paths that name no machine: API routes.
var keptPathPrefixes = []string{"/api/", "/v1/", "/ui/", "/upstream/"}

type anonymizer struct {
	modelsRoot string
	real       []string          // replaced machine names, longest first
	words      map[string]word   // those of real that are only a word of a name
	gen        map[string]string // lower-case real name or address -> generic
	mapping    map[string]string // generic -> real
	counts     map[string]int    // per prefix: addr, mac, host, path
}

// rawNode is a node as the status lists it, before anonymization.
type rawNode struct {
	ID, Hostname, Addr string
	Priority           int
	// Extra: not in the status view (a removed agent, a name only the
	// configuration has); named after the view's nodes, unless its id or
	// host name is one of theirs.
	Extra bool
}

// names are what n is called: its id, its host name, and each without its
// domain when that is more than a common word.
func (n rawNode) names() []string {
	out := []string{n.ID, n.Hostname}
	for _, h := range out[:2] {
		if l, _, ok := strings.Cut(h, "."); ok && len(hostWords(l)) > 0 {
			out = append(out, l)
		}
	}
	return out
}

func addrHost(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return strings.Trim(addr, "[]")
}

// newAnonymizer names the nodes node-a, node-b, ... by priority, then id.
// The model root becomes /models; each word of redact (a user name the
// tool cannot know) becomes name-N wherever it appears. globs are patterns
// of host names (exclude_nodes, a tier's match): only their words count.
func newAnonymizer(nodes []rawNode, modelsRoot string, globs []string, redact ...string) *anonymizer {
	a := &anonymizer{words: map[string]word{}, modelsRoot: strings.TrimSuffix(modelsRoot, "/"), gen: map[string]string{}, mapping: map[string]string{}, counts: map[string]int{}}
	if a.modelsRoot != "" && a.modelsRoot != "/models" {
		a.mapping["/models"] = a.modelsRoot
	}
	ns := append([]rawNode(nil), nodes...)
	sort.SliceStable(ns, func(i, j int) bool {
		if ns[i].Extra != ns[j].Extra {
			return ns[j].Extra
		}
		if ns[i].Priority != ns[j].Priority {
			return ns[i].Priority < ns[j].Priority
		}
		if ns[i].ID != ns[j].ID && (ns[i].ID == "" || ns[j].ID == "") {
			return ns[j].ID == "" // an agent before a name only the configuration has
		}
		if ns[i].ID != ns[j].ID {
			return ns[i].ID < ns[j].ID
		}
		return ns[i].Hostname < ns[j].Hostname
	})
	owners := map[string][]string{} // host word -> the generic names of its nodes
	named := 0
	for _, n := range ns {
		g := ""
		if n.Extra {
			for _, r := range n.names() {
				if g == "" {
					g = a.gen[strings.ToLower(r)]
				}
			}
		}
		if g == "" {
			g = "node-" + letters(named)
			named++
		}
		for _, w := range append(hostWords(n.ID), hostWords(n.Hostname)...) {
			if !slices.Contains(owners[w], g) {
				owners[w] = append(owners[w], g)
			}
		}
		for _, r := range append(n.names(), addrHost(n.Addr)) {
			if r == "" || a.gen[strings.ToLower(r)] != "" {
				continue
			}
			a.gen[strings.ToLower(r)] = g
			a.add(g, r)
		}
	}
	for _, w := range redact {
		if w = strings.TrimSpace(w); w == "" || a.gen[strings.ToLower(w)] != "" {
			continue
		}
		a.counts["name"]++
		g := fmt.Sprintf("name-%d", a.counts["name"])
		a.gen[strings.ToLower(w)] = g
		a.add(g, w)
	}
	for _, p := range globs {
		for _, w := range hostWords(p) {
			if owners[w] == nil {
				owners[w] = []string{} // no node's: a name of its own
			}
		}
	}
	words := make([]string, 0, len(owners))
	for w := range owners {
		words = append(words, w)
	}
	sort.Strings(words)
	for _, w := range words {
		if a.gen[w] != "" {
			continue // a whole name, or redacted
		}
		g := ""
		if o := owners[w]; len(o) == 1 {
			g = o[0]
		} else {
			a.counts["name"]++
			g = fmt.Sprintf("name-%d", a.counts["name"])
		}
		a.gen[w], a.words[w] = g, newWord(w)
		a.add(g, w)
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
			if reKey.MatchString(k) {
				out[a.str(k)] = redactAll(val)
				continue
			}
			if k == "match" {
				val = a.patterns(val)
			}
			out[a.str(k)] = a.value(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		next := false // the element after a secret-looking flag
		for i, e := range t {
			s, ok := e.(string)
			if next && ok && s != "" {
				out[i], next = "redacted", false
				continue
			}
			next = ok && reSecretFlag.MatchString(s)
			out[i] = a.value(e)
		}
		return out
	case string:
		return a.str(t)
	}
	return v
}

// redactAll is v with every string "redacted" and every map key
// redacted-N, its shape kept (numbers and booleans stay).
func redactAll(v any) any {
	switch t := v.(type) {
	case string:
		if t == "" {
			return t
		}
		return "redacted"
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = redactAll(e)
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for i, k := range keys {
			out[fmt.Sprintf("redacted-%d", i+1)] = redactAll(t[k])
		}
		return out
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
	s = reKeyPrefix.ReplaceAllStringFunc(s, func(string) string { return hold("redacted") })
	s = reFlagValue.ReplaceAllStringFunc(s, func(m string) string {
		sub := reFlagValue.FindStringSubmatch(m)
		if !reSecretFlag.MatchString(sub[2]) || sub[4] == "redacted" || strings.HasPrefix(sub[4], "\x00") {
			return m
		}
		return sub[1] + sub[2] + sub[3] + hold("redacted")
	})
	s = reMAC.ReplaceAllStringFunc(s, func(m string) string { return hold(a.fresh("mac", m)) })
	s = reMACDots.ReplaceAllStringFunc(s, func(m string) string { return hold(a.fresh("mac", m)) })
	s = reMACBare.ReplaceAllStringFunc(s, func(m string) string {
		if !macLike(m) {
			return m
		}
		return hold(a.fresh("mac", m))
	})
	s = reURL.ReplaceAllStringFunc(s, func(m string) string {
		sub := reURL.FindStringSubmatch(m)
		scheme, host := sub[1], sub[3] // sub[2], the user and password, is dropped
		if keepHost(host) || a.gen[strings.ToLower(host)] != "" || reIPv4.MatchString(host) {
			return hold(scheme) + host // a known name or an address: the rules below
		}
		return hold(scheme + a.fresh("host", host))
	})
	s = reUNC.ReplaceAllStringFunc(s, func(m string) string {
		host := reUNC.FindStringSubmatch(m)[1]
		if a.gen[strings.ToLower(host)] != "" || reIPv4.MatchString(host) {
			return m
		}
		return hold(`\\` + a.fresh("host", host) + `\`)
	})
	s = reEmail.ReplaceAllStringFunc(s, func(m string) string { return hold(a.fresh("email", m)) })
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
	s = reHostPort.ReplaceAllStringFunc(s, func(m string) string {
		sub := reHostPort.FindStringSubmatch(m)
		host := sub[1]
		if genericHost(host) || a.gen[strings.ToLower(host)] != "" || hostPortFile(host, sub[3]) {
			return m
		}
		return hold(a.fresh("host", host)) + ":" + sub[2]
	})
	s = rePath.ReplaceAllStringFunc(s, func(m string) string {
		sub := rePath.FindStringSubmatchIndex(m)
		p := m[sub[2]:sub[3]]
		if r := a.modelsRoot; r != "" && (p == r || strings.HasPrefix(p, r+"/")) {
			return m[:sub[2]] + hold("/models") + p[len(r):] // the rest: the rules below
		}
		if a.keepPath(p) {
			return m
		}
		return m[:sub[2]] + hold(a.fresh("path", p))
	})
	for _, r := range a.real {
		g := a.gen[strings.ToLower(r)]
		if w, ok := a.words[r]; ok {
			s = w.replace(s, func() string { return hold(g) })
			continue
		}
		if len(r) < 3 {
			if strings.EqualFold(s, r) {
				s = hold(g)
			}
			continue
		}
		s = replaceFold(s, r, func() string { return hold(g) })
	}
	s = reNameHex.ReplaceAllStringFunc(s, func(m string) string {
		if !nameHex(m) {
			return m
		}
		return hold(a.fresh("host", m))
	})
	for i, g := range held {
		s = strings.Replace(s, fmt.Sprintf("\x00%d\x00", i), g, 1)
	}
	return s
}

func keepHost(h string) bool {
	h = strings.ToLower(h)
	return h == "localhost" || h == "example.com" || h == "example.org" || h == "example.invalid" || strings.HasSuffix(h, ".example") || strings.HasSuffix(h, ".invalid")
}

// keepPath: an API route or a path of one segment ("/health") names no
// machine (the model root is rewritten before it is asked).
func (a *anonymizer) keepPath(p string) bool {
	if len(p) > 1 && p[1] == ':' {
		return false // a drive path: always somebody's machine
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
