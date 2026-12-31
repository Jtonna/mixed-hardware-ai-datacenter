package llama_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// The Go answers: what Potluck's own Go code gave for every case of the
// tests that hold the library to it. That code ran kind: llama profiles by
// itself and is being deleted, so its answers are kept in
// testdata/go-answers, one file per comparison, written at commit b1f3d32a.
// Each file begins with a note saying so.

const goAnswersDir = "testdata/go-answers"

var recordGo = flag.Bool("record-go-answers", false, "write testdata/go-answers and testdata/cases.json from the Go code")

// goMade is the note at the top of every file of Go answers.
func goMade(test string) string {
	return "What Potluck's own Go code answered in " + test + " (examples/engines/llama) at commit b1f3d32a, the last " +
		"state of the code that ran kind: llama profiles without a script. Written by that test with -record-go-answers " +
		"while the code was there. The code is deleted, so this file cannot be made again: do not edit or remove it."
}

// goFile is a file of Go answers: each key's answer as places in Values, so
// a value many cases share is written once.
type goFile struct {
	Made    string            `json:"made"`
	Answers map[string][]int  `json:"answers"`
	Values  []json.RawMessage `json:"values"`
}

// goAnswers is one test's file of Go answers.
type goAnswers struct {
	path  string
	f     goFile
	at    map[string]int  // recording: a value's place
	asked map[string]bool // the keys this run asked for
}

// openGo opens file for this test. When the test ends, every saved answer
// must have been asked for: a comparison that lost cases fails.
func openGo(t *testing.T, file string) *goAnswers {
	t.Helper()
	a := &goAnswers{path: filepath.Join(goAnswersDir, file+".json.gz"), at: map[string]int{}, asked: map[string]bool{}}
	if *recordGo {
		a.f.Made, a.f.Answers = goMade(t.Name()), map[string][]int{}
		t.Cleanup(func() {
			if !t.Failed() {
				a.write(t)
			}
		})
		return a
	}
	b, err := llamalib.ReadGz(a.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &a.f); err != nil {
		t.Fatalf("%s: %v", a.path, err)
	}
	if !strings.Contains(a.f.Made, "cannot be made again") || len(a.f.Answers) == 0 {
		t.Fatalf("%s: not a file of Go answers", a.path)
	}
	t.Cleanup(func() {
		if n := len(a.f.Answers) - len(a.asked); n > 0 && !t.Failed() {
			t.Errorf("%s: %d of %d saved Go answers were not compared", a.path, n, len(a.f.Answers))
		}
	})
	return a
}

// says is the Go answer for key, one element per value compared. now is
// what the Go code answers in this run: it is recorded, and otherwise the
// saved answer is held to it.
func (a *goAnswers) says(t *testing.T, key string, now ...any) []any {
	t.Helper()
	if *recordGo {
		at := make([]int, 0, len(now))
		for _, v := range now {
			s := encodeGo(v)
			i, ok := a.at[s]
			if !ok {
				i = len(a.f.Values)
				a.at[s] = i
				a.f.Values = append(a.f.Values, json.RawMessage(s))
			}
			at = append(at, i)
		}
		if old, ok := a.f.Answers[key]; ok && fmt.Sprint(old) != fmt.Sprint(at) {
			t.Fatalf("%s: two answers for %q", a.path, key)
		}
		a.f.Answers[key] = at
	}
	saved := a.saved(t, key)
	if s, n := encodeGo(saved), encodeGo(now); s != n {
		t.Fatalf("%s: %q: saved %s, the Go code now %s", a.path, key, s, n)
	}
	return saved
}

// saved is the file's answer for key.
func (a *goAnswers) saved(t *testing.T, key string) []any {
	t.Helper()
	at, ok := a.f.Answers[key]
	if !ok {
		t.Fatalf("%s holds no Go answer for %q: the case is new or changed, and the Go code is not there to be asked", a.path, key)
	}
	a.asked[key] = true
	out := make([]any, len(at))
	for i, n := range at {
		v, err := decodeGo(a.f.Values[n])
		if err != nil {
			t.Fatalf("%s: %q: %v", a.path, key, err)
		}
		out[i] = v
	}
	return out
}

func (a *goAnswers) write(t *testing.T) {
	keys := make([]string, 0, len(a.f.Answers))
	for k := range a.f.Answers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	comma := func(i, n int) string {
		if i < n-1 {
			return ","
		}
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "{\"made\": %s,\n\"answers\": {\n", encodeGo(a.f.Made))
	for i, k := range keys {
		at, _ := json.Marshal(a.f.Answers[k])
		fmt.Fprintf(&b, "%s: %s%s\n", encodeGo(k), at, comma(i, len(keys)))
	}
	b.WriteString("},\n\"values\": [\n")
	for i, v := range a.f.Values {
		fmt.Fprintf(&b, "%s%s\n", v, comma(i, len(a.f.Values)))
	}
	b.WriteString("]}\n")
	if err := llamalib.WriteGz(a.path, []byte(b.String())); err != nil {
		t.Error(err)
	}
}

// encodeGo writes a value as JSON that keeps a whole float apart from an
// int (1.0 and 1) and orders a map's keys.
func encodeGo(v any) string {
	switch x := norm(v).(type) {
	case []any:
		l := make([]string, len(x))
		for i, e := range x {
			l[i] = encodeGo(e)
		}
		return "[" + strings.Join(l, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			keys[i] = encodeGo(k) + ":" + encodeGo(x[k])
		}
		return "{" + strings.Join(keys, ",") + "}"
	case float64:
		s := strconv.FormatFloat(x, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		return s
	case string, bool, int64:
		b, err := json.Marshal(x)
		if err != nil {
			panic(err)
		}
		return string(b)
	default:
		panic(fmt.Sprintf("encodeGo: %T", v))
	}
}

func decodeGo(b []byte) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return numbersGo(v)
}

func numbersGo(v any) (any, error) {
	var err error
	switch x := v.(type) {
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return x.Float64()
		}
		return x.Int64()
	case []any:
		for i := range x {
			if x[i], err = numbersGo(x[i]); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k := range x {
			if x[k], err = numbersGo(x[k]); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

// stringsOf is a saved list of strings.
func stringsOf(v any) []string {
	l := v.([]any)
	out := make([]string, len(l))
	for i, e := range l {
		out[i] = e.(string)
	}
	return out
}

// Every file of Go answers belongs to a test that reads it.
func TestGoAnswersAreAllUsed(t *testing.T) {
	src := ""
	tests, _ := filepath.Glob("*_test.go")
	for _, f := range tests {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src += string(b)
	}
	files, _ := filepath.Glob(filepath.Join(goAnswersDir, "*.json.gz"))
	if len(files) == 0 && !*recordGo {
		t.Fatal("no Go answers")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json.gz")
		if !strings.Contains(src, `openGo(t, "`+name+`")`) {
			t.Errorf("%s is read by no test", f)
		}
	}
}
