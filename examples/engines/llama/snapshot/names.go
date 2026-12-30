package snapshot

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Where a fleet's node names are found, and the words of them people put
// in profile and benchmark names ("tower" of tower-llm in s1-tower-alone).

// commonWords are words of host names that name no machine: kinds of
// machine, network suffixes, roles, and the words a configuration, a plan,
// a script or a generic name is written with. They are neither replaced
// nor reported; --redact WORD replaces one all the same.
var commonWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`
		desktop laptop notebook computer machine workstation server servers host hosts node nodes box rig runner worker workers
		client agent agents scheduler potluck cluster fleet local localhost lan home internal corp localdomain arpa
		example invalid org com net www linux windows win ubuntu debian macos darwin android arm64 amd64 x86 x64
		gpu gpus cpu cpus igpu npu tpu rtx gtx cuda vulkan rocm metal nvidia amd intel
		llm llms llama gguf model models chat audio image images video embed embedding rerank bench benchmark benchmarks test tests
		dev prod staging main the and for not new old all any one two out get set def req plan plans role roles return true false none
		http https api url addr mac email name names path pattern redacted auto idle ready busy free live used place placed placement
		engine engines build builds profile profiles tier tiers config settings file files script program container memory device
		devices budget split need needs margin share start stop evict queue reject serve helper unknown synthetic snapshot`) {
		m[w] = true
	}
	return m
}()

// hostWords are the words of a node's name that may name it elsewhere, in
// lower case: its parts between punctuation, and a part without its number
// (labbox of labbox2). Left out: commonWords, numbers and parts under 3
// characters.
func hostWords(name string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		stem := strings.TrimRight(w, "0123456789")
		if stem == "" || commonWords[w] || commonWords[stem] {
			continue
		}
		words := []string{w}
		if !strings.ContainsAny(stem, "0123456789") {
			words = append(words, stem)
		}
		for _, x := range words {
			if utf8.RuneCountInString(x) >= 3 && !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return out
}

// word finds one string in another, in any case. A whole one is found only
// where it is a word of its own: no letter beside it (a change from lower
// to upper case also ends a word), nor a digit beside a digit of it.
type word struct {
	text  string
	re    *regexp.Regexp
	whole bool
}

// newWord is a host word: found anywhere from 5 characters, a shorter one
// only as a word of its own, so a node named mesa does not rewrite
// "message".
func newWord(w string) word {
	return word{text: w, re: regexp.MustCompile(`(?i)` + regexp.QuoteMeta(w)), whole: utf8.RuneCountInString(w) < 5}
}

// spans are the places of w in s.
func (w word) spans(s string) [][]int {
	var out [][]int
	for _, m := range w.re.FindAllStringIndex(s, -1) {
		if w.whole {
			before, _ := utf8.DecodeLastRuneInString(s[:m[0]])
			first, _ := utf8.DecodeRuneInString(s[m[0]:])
			last, _ := utf8.DecodeLastRuneInString(s[:m[1]])
			after, _ := utf8.DecodeRuneInString(s[m[1]:])
			if joined(before, first) || joined(last, after) {
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// joined: a and b, beside each other, belong to one word.
func joined(a, b rune) bool {
	if unicode.IsDigit(a) && unicode.IsDigit(b) {
		return true
	}
	return unicode.IsLetter(a) && unicode.IsLetter(b) && !(unicode.IsLower(a) && unicode.IsUpper(b))
}

func (w word) replace(s string, with func() string) string {
	var b strings.Builder
	at := 0
	for _, m := range w.spans(s) {
		b.WriteString(s[at:m[0]])
		b.WriteString(with())
		at = m[1]
	}
	b.WriteString(s[at:])
	return b.String()
}

// Fields of the configuration, the status and the plans whose value is a
// node's name or id, or (exclude_nodes, a tier's hostname) a pattern of one.
var (
	nodeListFields = map[string]bool{"force_nodes": true, "no_auto_nodes": true, "exclude_nodes": true, "pinned_nodes": true}
	nodeFields     = map[string]bool{"local_node": true, "host_node": true, "hostname": true}
	nodeMapFields  = map[string]bool{"node_overrides": true}
)

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// nodeNames calls f on every string of v in a field that names a node.
func nodeNames(path string, v any, f func(path, name string)) {
	switch t := v.(type) {
	case map[string]any:
		for _, k := range sortedMapKeys(t) {
			p := path + "." + k
			switch e := t[k].(type) {
			case string:
				if nodeFields[k] && e != "" {
					f(p, e)
				}
			case []any:
				for i, x := range e {
					if s, ok := x.(string); ok && nodeListFields[k] && s != "" {
						f(fmt.Sprintf("%s[%d]", p, i), s)
					}
				}
			case map[string]any:
				if nodeMapFields[k] {
					for _, n := range sortedMapKeys(e) {
						f(p+"."+n, n)
					}
				}
			}
			nodeNames(p, t[k], f)
		}
	case []any:
		for i, e := range t {
			nodeNames(fmt.Sprintf("%s[%d]", path, i), e, f)
		}
	}
}

// isGlob: a pattern of names, not one.
func isGlob(s string) bool { return strings.ContainsAny(s, "*?[") }

var (
	// reGeneric is a name the anonymizer writes.
	reGeneric = regexp.MustCompile(`\b(?:node-[a-z]{1,3}|(?:host|addr|path|mac|email|name|pattern)-\d+)\b`)
	reAlnum   = regexp.MustCompile(`[\pL\pN]`)
	// reNameHex is a host name made of a word and 8 hex digits, as devices
	// named after their hardware address have (nameHex: a letter and a
	// digit among the 8, so a date or a number is not one).
	reNameHex = regexp.MustCompile(`(?i)\b[a-z][a-z0-9]*-[0-9a-f]{8}\b`)
)

func nameHex(m string) bool {
	h := strings.ToLower(m[len(m)-8:])
	return strings.ContainsAny(h, "abcdef") && strings.ContainsAny(h, "0123456789")
}
