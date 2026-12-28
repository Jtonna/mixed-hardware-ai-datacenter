// Package wiremap maps between Potluck's request log and a model server's
// wire format, for script profiles (plan(request_defaults=, usage=)):
//
//   - Defaults: keys inserted into a request body that lacks them, so the
//     model server reports what the request log needs (for example the
//     final usage of a stream). The keys are limited to an allowlist of
//     reporting keys declared here (Insertable): a profile can never set a
//     sampling or output setting through them.
//   - Usage: where in a response the request log's token counts, rates and
//     times are, as JSON pointers, defaulting to the OpenAI usage object.
//
// Both are compiled once when a plan is made; the proxy applies them to
// every request of the instance. The package knows no engine: the
// allowlist is data, each entry argued in its comment.
package wiremap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Bounds on what a plan may declare.
const (
	MaxPointerBytes = 128
	MaxSegments     = 8
	MaxAlternatives = 4
	MaxTerms        = 3
)

// pointer is a parsed JSON pointer: "/a/b/0" is a, b, 0.
type pointer struct {
	raw  string
	segs []string
}

// parsePointer checks a JSON pointer against the bounds. Segments are
// limited to letters, digits, "_" and "-" (so no pointer escapes are
// needed); an all-digit segment indexes an array. A segment that could only
// be a bad array index is refused: "-" alone (RFC 6901's "past the end",
// never a value), a negative number, or a number with a leading zero.
func parsePointer(s string) (pointer, error) {
	switch {
	case !strings.HasPrefix(s, "/"):
		return pointer{}, fmt.Errorf("%q is not a JSON pointer: it must start with /", s)
	case len(s) > MaxPointerBytes:
		return pointer{}, fmt.Errorf("%q is longer than %d bytes", s, MaxPointerBytes)
	}
	segs := strings.Split(s[1:], "/")
	if len(segs) > MaxSegments {
		return pointer{}, fmt.Errorf("%q has more than %d segments", s, MaxSegments)
	}
	for _, seg := range segs {
		if seg == "" {
			return pointer{}, fmt.Errorf("%q has an empty segment", s)
		}
		for _, c := range seg {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				return pointer{}, fmt.Errorf("%q: segment %q may hold only letters, digits, _ and -", s, seg)
			}
		}
		if badIndex(seg) {
			return pointer{}, fmt.Errorf("%q: segment %q is not an array index (0, 1, 2, ...: no sign, no leading zero, not -)", s, seg)
		}
	}
	return pointer{raw: s, segs: segs}, nil
}

// badIndex: seg is "-", or a number that is not a canonical array index
// ("-1", "-0", "01").
func badIndex(seg string) bool {
	if seg == "-" {
		return true
	}
	digits := strings.TrimPrefix(seg, "-")
	if digits == "" || strings.TrimLeft(digits, "0123456789") != "" {
		return false // not a number: an object key
	}
	return digits != seg || len(digits) > 1 && digits[0] == '0'
}

// index reads seg as an index into an array of n elements.
func index(seg string, n int) (int, bool) {
	if seg == "" || seg[0] < '0' || seg[0] > '9' || len(seg) > 1 && seg[0] == '0' {
		return 0, false
	}
	i, err := strconv.Atoi(seg)
	if err != nil || i < 0 || i >= n {
		return 0, false
	}
	return i, true
}

// LastObject decodes the JSON object that follows the last occurrence of
// the quoted key (and a colon) in b that is followed by a complete object;
// nil when there is none. b may start in the middle of a document (the
// tail of a response, or the last events of a stream). A key inside a
// JSON string is escaped (\"usage\") and so never matches.
func LastObject(b []byte, key string) map[string]any {
	quoted := []byte(`"` + key + `"`)
	end := len(b)
	for end > 0 {
		i := bytes.LastIndex(b[:end], quoted)
		if i < 0 {
			return nil
		}
		end = i
		rest := bytes.TrimLeft(b[i+len(quoted):], " \t\r\n")
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		rest = bytes.TrimLeft(rest[1:], " \t\r\n")
		if len(rest) == 0 || rest[0] != '{' {
			continue
		}
		var m map[string]any
		if err := json.NewDecoder(bytes.NewReader(rest)).Decode(&m); err == nil {
			return m
		} else if errors.Is(err, io.EOF) {
			continue
		}
	}
	return nil
}
