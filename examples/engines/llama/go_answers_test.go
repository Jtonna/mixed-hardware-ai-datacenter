package llama_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/libtest"
)

// The Go answers: what Potluck's own Go code gave for every case of the
// tests that hold the library to it. That code ran kind: llama profiles
// without a script and is deleted; its answers are in testdata/go-answers,
// one file per comparison, recorded at commit b1f3d32a. Each file begins
// with a note saying so. They cannot be recorded again, so a test may lose
// or change a case only with a reason written beside it.

const goAnswersDir = "testdata/go-answers"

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
	asked map[string]bool // the keys this run asked for
}

// openGo opens file for this test. When the test ends, every saved answer
// must have been asked for: a comparison that lost cases fails.
func openGo(t *testing.T, file string) *goAnswers {
	t.Helper()
	a := &goAnswers{path: filepath.Join(goAnswersDir, file+".json.gz"), asked: map[string]bool{}}
	b, err := libtest.ReadGz(a.path)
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

// saved is the Go answer for key, one element per value compared.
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

// decodeGo reads a value: a number written with a point or an exponent is
// a float, any other an int.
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
	if len(files) == 0 {
		t.Fatal("no Go answers")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json.gz")
		if !strings.Contains(src, `openGo(t, "`+name+`")`) {
			t.Errorf("%s is read by no test", f)
		}
	}
}
