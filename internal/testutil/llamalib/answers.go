package llamalib

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkjson"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/genericguard"
)

// Saved answers: every distinct call the differential tests make of a
// library function, with its answer, written after those tests found no
// difference from the Go code. TestSavedAnswers replays them through the
// library alone, so what the Go code answered stays checked where that code
// is not there to be asked.
//
// After a wanted change of an answer, or for new cases:
//
//	go test ./examples/engines/llama ./internal/scheduler ./internal/fitparams -args -update-library-answers

//
// The set "planner" is written once and by no run: what the scheduler's
// projection planner gave for every call of its tests, recorded at commit
// 44631aec. TestR6cPlannerNeedsEqualPlanMemoryRows holds the same functions
// to the planner as it is now.

var update = flag.Bool("update-library-answers", false, "rewrite the llama library's saved answers from this package's differential tests")

// Updating says whether this run rewrites saved answers.
func Updating() bool { return *update }

// machineWords are the hardware words some tests use as node ids and model
// names; saved data says zone instead.
var machineWords = regexp.MustCompile(`(?i)\bconsole|\bpod\b`)

// Neutral is s without them.
func Neutral(s string) string { return machineWords.ReplaceAllString(s, "zone") }

// WriteGz writes b compressed, the same bytes for the same b.
func WriteGz(path string, b []byte) error {
	var out bytes.Buffer
	z, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return err
	}
	if _, err := z.Write(b); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, out.Bytes(), 0o644)
}

// ReadGz reads what WriteGz wrote, and refuses data that names hardware.
func ReadGz(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if w := genericguard.Words.Find(b); w != nil {
		return nil, fmt.Errorf("%s: names %q; saved data must be neutral", path, w)
	}
	return b, nil
}

// answer is one call: the arguments' and the result's JSON texts.
type answer struct {
	name   string
	args   []string
	result string
}

func (a answer) key() string { return a.name + "\x00" + strings.Join(a.args, "\x00") }

var rec struct {
	sync.Mutex
	calls map[string]answer
	bad   []string // calls that cannot be saved
}

// CallStar calls function name of the library globals g; the differential
// tests make every library call with it, so it can be saved.
func CallStar(th *starlark.Thread, g starlark.StringDict, name string, args starlark.Tuple) (starlark.Value, error) {
	fn, ok := g[name]
	if !ok {
		return nil, fmt.Errorf("the library has no %s", name)
	}
	if !*update {
		return starlark.Call(th, fn, args, nil)
	}
	// the arguments' texts first: a function may change a list it is given
	a := answer{name: name}
	var bad error
	for _, v := range args {
		s, err := encode(v)
		if err != nil {
			bad = err
			break
		}
		a.args = append(a.args, s)
	}
	v, err := starlark.Call(th, fn, args, nil)
	if err != nil {
		return nil, err
	}
	if bad == nil {
		a.result, bad = encode(v)
	}
	rec.Lock()
	defer rec.Unlock()
	if bad != nil {
		rec.bad = append(rec.bad, fmt.Sprintf("%s: %v", name, bad))
		return v, nil
	}
	if rec.calls == nil {
		rec.calls = map[string]answer{}
	}
	rec.calls[a.key()] = a
	return v, nil
}

func encode(v starlark.Value) (string, error) {
	r, err := starlark.Call(&starlark.Thread{Name: "encode"}, starlarkjson.Module.Members["encode"], starlark.Tuple{v}, nil)
	if err != nil {
		return "", err
	}
	return string(r.(starlark.String)), nil
}

func answersPath(set string) string {
	_, self, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(self), "testdata", "answers-"+set+".json.gz")
}

// saved is an answers file. Values holds each argument and result once;
// a call is its function's name, its arguments' places in Values and its
// result's.
type saved struct {
	Calls  map[string][][]int `json:"calls"`
	Values []json.RawMessage  `json:"values"`
}

// SaveAnswers is the last step of a package's TestMain: with
// -update-library-answers it writes set's file from the calls made, when
// every test and differential passed (code 0) and none was left out. It
// returns the exit code.
func SaveAnswers(set string, code int) int {
	if !*update || code != 0 {
		return code
	}
	fail := func(f string, a ...any) int {
		fmt.Fprintf(os.Stderr, "saved answers: "+f+"\n", a...)
		return 1
	}
	for _, f := range []string{"test.run", "test.skip"} {
		if fl := flag.Lookup(f); fl != nil && fl.Value.String() != "" {
			return fail("not written: the whole package must run, without -%s", strings.TrimPrefix(f, "test."))
		}
	}
	rec.Lock()
	defer rec.Unlock()
	if len(rec.bad) > 0 {
		return fail("not written: %d calls cannot be saved, the first: %s", len(rec.bad), rec.bad[0])
	}
	l, err := Load()
	if err != nil {
		return fail("%v", err)
	}
	calls := map[string]answer{}
	for _, a := range rec.calls {
		n := answer{name: a.name, result: Neutral(a.result)}
		for _, s := range a.args {
			n.args = append(n.args, Neutral(s))
		}
		calls[n.key()] = n
	}
	keys := make([]string, 0, len(calls))
	for k, a := range calls {
		if d := l.replay(a); d != "" {
			return fail("not written: a call does not replay: %s", d)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out, at := saved{Calls: map[string][][]int{}}, map[string]int{}
	place := func(s string) int {
		i, ok := at[s]
		if !ok {
			i = len(out.Values)
			at[s] = i
			out.Values = append(out.Values, json.RawMessage(s))
		}
		return i
	}
	for _, k := range keys {
		a := calls[k]
		c := make([]int, 0, len(a.args)+1)
		for _, s := range a.args {
			c = append(c, place(s))
		}
		out.Calls[a.name] = append(out.Calls[a.name], append(c, place(a.result)))
	}
	if err := out.write(answersPath(set)); err != nil {
		return fail("%v", err)
	}
	fmt.Fprintf(os.Stderr, "saved answers: %d calls of %d functions, %d values\n", len(keys), len(out.Calls), len(out.Values))
	return 0
}

// write writes a line per function and per value.
func (s saved) write(path string) error {
	var b bytes.Buffer
	names := make([]string, 0, len(s.Calls))
	for n := range s.Calls {
		names = append(names, n)
	}
	sort.Strings(names)
	b.WriteString("{\"calls\": {\n")
	for i, n := range names {
		c, err := json.Marshal(s.Calls[n])
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%q: %s%s\n", n, c, comma(i, len(names)))
	}
	b.WriteString("},\n\"values\": [\n")
	for i, v := range s.Values {
		fmt.Fprintf(&b, "%s%s\n", v, comma(i, len(s.Values)))
	}
	b.WriteString("]}\n")
	return WriteGz(path, b.Bytes())
}

func comma(i, n int) string {
	if i < n-1 {
		return ","
	}
	return ""
}

// readAnswers is set's file as calls.
func readAnswers(set string) ([]answer, error) {
	b, err := ReadGz(answersPath(set))
	if err != nil {
		return nil, err
	}
	var s saved
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", set, err)
	}
	var out []answer
	for name, calls := range s.Calls {
		for _, c := range calls {
			a := answer{name: name}
			for i, at := range c {
				if at < 0 || at >= len(s.Values) {
					return nil, fmt.Errorf("%s: a call of %s names value %d of %d", set, name, at, len(s.Values))
				}
				if v := string(s.Values[at]); i < len(c)-1 {
					a.args = append(a.args, v)
				} else {
					a.result = v
				}
			}
			out = append(out, a)
		}
	}
	return out, nil
}

// replay makes the call again and says how the answer differs from the
// saved one ("" when it does not).
func (l *Lib) replay(a answer) string {
	where := func() string { return fmt.Sprintf("%s(%.400s)", a.name, strings.Join(a.args, ", ")) }
	fn, ok := l.g[a.name]
	if !ok {
		return "the library has no " + a.name
	}
	args := make(starlark.Tuple, len(a.args))
	for i, s := range a.args {
		v, err := decodeValue(s)
		if err != nil {
			return where() + ": " + err.Error()
		}
		args[i] = v
	}
	v, err := starlark.Call(&starlark.Thread{Name: a.name}, fn, args, nil)
	if err != nil {
		return where() + ": " + err.Error()
	}
	got, err := encode(v)
	if err != nil {
		return where() + ": " + err.Error()
	}
	if got == a.result {
		return ""
	}
	want, err := decodeValue(a.result)
	if err != nil {
		return where() + ": " + err.Error()
	}
	back, err := decodeValue(got)
	if err != nil {
		return where() + ": " + err.Error()
	}
	if d := Diff(FromStar(want), FromStar(back)); d != "" {
		return where() + ": " + d
	}
	return where() + ": saved " + a.result + ", now " + got
}

// decodeValue reads a JSON text as a value a function may change (DecodeJSON
// freezes it).
func decodeValue(s string) (starlark.Value, error) {
	return starlark.Call(&starlark.Thread{Name: "decode"}, starlarkjson.Module.Members["decode"], starlark.Tuple{starlark.String(s)}, nil)
}
