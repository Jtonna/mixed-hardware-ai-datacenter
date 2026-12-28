package wiremap

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The request-log fields a usage mapping fills, by their names in
// /api/requests. The token fields are whole numbers of 0 or more; the
// others are any number.
const (
	TokensIn     = "tokens_in"     // every prompt token, reused ones included
	TokensReused = "tokens_reused" // prompt tokens reused from the cache
	TokensOut    = "tokens_out"
	PrefillTPS   = "prefill_tps"
	DecodeTPS    = "decode_tps"
	PrefillMS    = "prefill_ms"
	DecodeMS     = "decode_ms"
)

var fields = []string{TokensIn, TokensReused, TokensOut, PrefillTPS, DecodeTPS, PrefillMS, DecodeMS}

func isTokenField(f string) bool { return f == TokensIn || f == TokensReused || f == TokensOut }

// OpenAI is where the OpenAI usage object keeps each field (chat,
// completions and embeddings name the counts prompt_ and completion_
// tokens, the Responses API input_ and output_tokens). A usage mapping
// starts from it; a field it does not name stays unknown.
var OpenAI = map[string][]string{
	TokensIn:     {"/usage/prompt_tokens", "/usage/input_tokens"},
	TokensReused: {"/usage/prompt_tokens_details/cached_tokens", "/usage/input_tokens_details/cached_tokens"},
	TokensOut:    {"/usage/completion_tokens", "/usage/output_tokens"},
}

// Usage says where a response keeps the request log's figures.
type Usage struct {
	// src is the mapping as given, every field filled in (OpenAI's
	// alternatives for the fields the plan did not name).
	src  map[string][]string
	alts map[string][][]pointer // field -> alternatives -> terms
}

// maxAltBytes bounds one alternative before it is split into terms: its
// terms at their longest, with " + " between them.
const maxAltBytes = MaxTerms*(MaxPointerBytes+3) - 3

// maxCount bounds a token count read from an answer: a larger number (or
// one that would not fit an int) is not a count, and reads as unknown.
const maxCount = 1 << 40

// ParseUsage checks a plan's usage mapping. Each field (one of the
// request-log names above) maps to one alternative or a list of them: the
// first that gives a number is the figure. An alternative is a JSON
// pointer, or for a token count a sum "/a/x + /a/y" (the first term must
// be there; each further one is added when it is). An empty list leaves
// the field unread. The fields the mapping leaves out take the OpenAI
// usage object's places.
//
// A pointer's first segment names an object key; the object read is the
// last complete one under that key in the end of the response (a stream's
// end holds many events, so the pointer is not anchored at one document's
// root), and the other segments walk into it. So a pointer has at least
// two segments.
func ParseUsage(m map[string][]string) (*Usage, error) {
	src := map[string][]string{}
	for _, f := range fields {
		src[f] = slices.Clone(OpenAI[f])
	}
	for _, f := range slices.Sorted(maps.Keys(m)) {
		if _, ok := src[f]; !ok {
			return nil, fmt.Errorf("%q is not a request-log field (fields: %s)", f, strings.Join(fields, ", "))
		}
		if len(m[f]) > MaxAlternatives {
			return nil, fmt.Errorf("%s: %d alternatives, at most %d", f, len(m[f]), MaxAlternatives)
		}
		src[f] = slices.Clone(m[f])
	}
	u := &Usage{src: src, alts: map[string][][]pointer{}}
	for _, f := range fields {
		for _, alt := range src[f] {
			if len(alt) > maxAltBytes {
				return nil, fmt.Errorf("%s: an alternative of %d bytes, at most %d", f, len(alt), maxAltBytes)
			}
			terms := strings.Split(alt, "+")
			if len(terms) > 1 && !isTokenField(f) {
				return nil, fmt.Errorf("%s: %q: only a token count may be a sum", f, alt)
			}
			if len(terms) > MaxTerms {
				return nil, fmt.Errorf("%s: %q has %d terms, at most %d", f, alt, len(terms), MaxTerms)
			}
			var ps []pointer
			for _, term := range terms {
				p, err := parsePointer(strings.TrimSpace(term))
				if err != nil {
					return nil, fmt.Errorf("%s: %v", f, err)
				}
				if len(p.segs) < 2 {
					return nil, fmt.Errorf("%s: %q names an object, not a figure inside one (for example /usage/prompt_tokens)", f, p.raw)
				}
				ps = append(ps, p)
			}
			u.alts[f] = append(u.alts[f], ps)
		}
	}
	return u, nil
}

// Map is the whole mapping, the OpenAI places included.
func (u *Usage) Map() map[string][]string {
	if u == nil {
		return nil
	}
	out := make(map[string][]string, len(u.src))
	for f, alts := range u.src {
		out[f] = append([]string{}, alts...)
	}
	return out
}

// MarshalJSON writes the whole mapping.
func (u *Usage) MarshalJSON() ([]byte, error) { return json.Marshal(u.Map()) }

// Figures are what one response said; -1 for each that it did not.
type Figures struct {
	TokensIn, TokensReused, TokensOut          int
	PrefillTPS, DecodeTPS, PrefillMS, DecodeMS float64
}

// Read finds the figures in the end of a response (a JSON body, or the
// last events of a stream).
func (u *Usage) Read(tail []byte) Figures {
	objs := map[string]map[string]any{}
	object := func(key string) map[string]any {
		o, ok := objs[key]
		if !ok {
			o = LastObject(tail, key)
			objs[key] = o
		}
		return o
	}
	value := func(p pointer) (float64, bool) {
		var v any = object(p.segs[0])
		for _, seg := range p.segs[1:] {
			switch x := v.(type) {
			case map[string]any:
				v = x[seg]
			case []any:
				i, ok := index(seg, len(x))
				if !ok {
					return 0, false
				}
				v = x[i]
			default:
				return 0, false
			}
		}
		f, ok := v.(float64)
		return f, ok
	}
	count := func(f string) int {
		for _, terms := range u.alts[f] {
			first, ok := value(terms[0])
			if !ok || first < 0 || first > maxCount {
				continue
			}
			n := int(first)
			for _, t := range terms[1:] {
				if v, ok := value(t); ok && v > 0 && v <= maxCount {
					n += int(v)
				}
			}
			return n
		}
		return -1
	}
	number := func(f string) float64 {
		for _, terms := range u.alts[f] {
			if v, ok := value(terms[0]); ok {
				return v
			}
		}
		return -1
	}
	return Figures{
		TokensIn: count(TokensIn), TokensReused: count(TokensReused), TokensOut: count(TokensOut),
		PrefillTPS: number(PrefillTPS), DecodeTPS: number(DecodeTPS), PrefillMS: number(PrefillMS), DecodeMS: number(DecodeMS),
	}
}
