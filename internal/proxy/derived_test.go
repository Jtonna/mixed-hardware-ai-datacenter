package proxy

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// timedStream is one recorded answer of a real llama-server: every read
// as the network gave it, with its time after the request was sent
// (testdata/timed/record.go wrote them).
type timedStream struct {
	Name  string `json:"name"`
	Reads []struct {
		AtNS int64  `json:"at_ns"`
		Data string `json:"data"`
	} `json:"reads"`
}

func loadTimedStreams(t *testing.T) []timedStream {
	t.Helper()
	f, err := os.Open("testdata/timed/llama_streams.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var ss []timedStream
	if err := json.NewDecoder(zr).Decode(&ss); err != nil {
		t.Fatal(err)
	}
	return ss
}

// derivedVsReported is one recorded stream: what the proxy derives from
// its timing, and what llama-server reported for itself.
type derivedVsReported struct {
	name                          string
	in, reused, out               int
	prefill, decode               float64 // derived; 0: not derived
	reportedPrefill, reportedDec  float64
	firstMS, decodeMS, prefillSpn float64
	// the alternatives the release review asked to weigh: decode as
	// completion / (ended - first), prefill as every prompt token, cached
	// ones included, over (first - sent); 0 where the floors leave none
	altDecode, altPrefill float64
	// raw decode with no token floor, (n-1) and, after finish_reason
	// "stop", (n-2): the short-answer choice (0: under the interval floor)
	rawDecode, stopDecode float64
}

// replayTimed runs the proxy's first-token scan over a recorded stream at
// its recorded times, reads the counts the OpenAI way (no rates: as for an
// engine that reports none) and derives the rates.
func replayTimed(t *testing.T, s timedStream) derivedVsReported {
	t.Helper()
	sent := time.Unix(0, 0)
	var first, last, end time.Time
	scan := tokenScan{every: true}
	var all bytes.Buffer
	for _, r := range s.Reads {
		at := time.Unix(0, r.AtNS)
		res := scan.feed([]byte(r.Data))
		if first.IsZero() && (res.token || res.fromData) {
			first = at
		}
		if res.last {
			last = at
		}
		end = at
		all.WriteString(r.Data)
	}
	if res := scan.finish(); res.token || res.fromData || res.last {
		if first.IsZero() && (res.token || res.fromData) {
			first = end
		}
		if res.last {
			last = end
		}
	}
	openai, err := wiremap.ParseUsage(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := openai.Read(all.Bytes())
	d := derivedVsReported{name: s.Name, in: f.TokensIn, reused: f.TokensReused, out: f.TokensOut}
	d.prefill, d.decode = DeriveRates(f.TokensIn, f.TokensReused, f.TokensOut, sent, first, last)
	if tm := wiremap.LastObject(all.Bytes(), "timings"); tm != nil {
		d.reportedPrefill, _ = tm["prompt_per_second"].(float64)
		d.reportedDec, _ = tm["predicted_per_second"].(float64)
	}
	if !first.IsZero() {
		d.firstMS, d.decodeMS = float64(first.Sub(sent).Microseconds())/1000, float64(last.Sub(first).Microseconds())/1000
	}
	if d.decode > 0 {
		d.altDecode = float64(f.TokensOut) / last.Sub(first).Seconds()
	}
	if span := last.Sub(first); !first.IsZero() && !last.IsZero() && span >= MinDecodeInterval && f.TokensOut >= 2 {
		d.rawDecode = float64(f.TokensOut-1) / span.Seconds()
		n := f.TokensOut - 1
		if bytes.Contains(all.Bytes(), []byte(`"finish_reason":"stop"`)) && n > 1 {
			n--
		}
		d.stopDecode = float64(n) / span.Seconds()
	}
	if !first.IsZero() && first.Sub(sent) >= MinPrefillSpan && f.TokensIn > 0 {
		d.altPrefill = float64(f.TokensIn) / first.Sub(sent).Seconds()
	}
	return d
}

// The differential: on recorded streams of a real llama-server, which did
// report its own rates, the rates derived from the proxy's timing alone
// against the reported ones. Decode must be within decodeTolerance on
// every stream of more than longStream tokens; the whole distribution is
// logged, outliers included, and the shorter streams are reported too.
// Prefill is a lower bound (its interval holds more than the prompt): it
// must never be above the reported rate, and its ratio is logged.
const (
	longStream      = 32
	decodeTolerance = 0.10
)

func TestDerivedRatesAgainstLlamaServer(t *testing.T) {
	ss := loadTimedStreams(t)
	if len(ss) < 60 {
		t.Fatalf("%d recorded streams", len(ss))
	}
	var long, short []float64 // decode: derived / reported - 1
	var altLong, altShort []float64
	byTokens := map[string][]float64{} // decode error by answer length
	var prefillRatio, altPrefillRatio []float64
	var lines []string
	noDecode, noPrefill := 0, 0
	for _, s := range ss {
		d := replayTimed(t, s)
		if d.out < 0 || d.in < 0 {
			t.Fatalf("%s: counts %d/%d: not a usable recording", s.Name, d.in, d.out)
		}
		if d.reportedDec <= 0 { // one token: the engine has no decode rate either
			if d.decode != 0 {
				t.Errorf("%s: %d tokens, the engine reported no decode rate, derived %.1f", s.Name, d.out, d.decode)
			}
			d.reportedDec = math.NaN()
		}
		line := fmt.Sprintf("%-42s in %5d reused %5d out %4d | first %7.1f ms, decode span %7.1f ms | decode %7.1f vs %7.1f",
			d.name, d.in, d.reused, d.out, d.firstMS, d.decodeMS, d.decode, d.reportedDec)
		switch {
		case math.IsNaN(d.reportedDec):
			noDecode++
			line += " (one token: none reported, none derived)"
		case d.decode == 0:
			noDecode++
			line += " (not derived)"
		case d.out > longStream:
			long = append(long, d.decode/d.reportedDec-1)
			altLong = append(altLong, d.altDecode/d.reportedDec-1)
			line += fmt.Sprintf(" %+.1f%%", 100*(d.decode/d.reportedDec-1))
		default:
			short = append(short, d.decode/d.reportedDec-1)
			altShort = append(altShort, d.altDecode/d.reportedDec-1)
			line += fmt.Sprintf(" %+.1f%% (short)", 100*(d.decode/d.reportedDec-1))
		}
		if d.decode > 0 {
			b := "33 and more"
			switch {
			case d.out <= 8:
				b = "2 to 8"
			case d.out <= 16:
				b = "9 to 16"
			case d.out <= 32:
				b = "17 to 32"
			}
			byTokens[b] = append(byTokens[b], d.decode/d.reportedDec-1)
		}
		if d.altPrefill > 0 && d.reportedPrefill > 0 {
			altPrefillRatio = append(altPrefillRatio, d.altPrefill/d.reportedPrefill)
		}
		if d.prefill == 0 {
			noPrefill++
			line += " | prefill not derived"
		} else {
			r := d.prefill / d.reportedPrefill
			prefillRatio = append(prefillRatio, r)
			line += fmt.Sprintf(" | prefill %8.1f vs %8.1f (%.2f)", d.prefill, d.reportedPrefill, r)
			if r > 1.0 {
				t.Errorf("%s: derived prefill %.1f above the reported %.1f: it must be a lower bound", s.Name, d.prefill, d.reportedPrefill)
			}
		}
		lines = append(lines, line)
	}
	t.Log("per stream:\n" + strings.Join(lines, "\n"))
	t.Logf("decode, streams over %d tokens (%d): %s", longStream, len(long), dist(long))
	t.Logf("decode, shorter streams with a rate (%d): %s", len(short), dist(short))
	t.Logf("decode not derived: %d streams (fewer than %d tokens or a span under %s)", noDecode, MinDecodeTokens, MinDecodeInterval)
	t.Logf("prefill derived/reported (%d): %s; not derived: %d", len(prefillRatio), distRatio(prefillRatio), noPrefill)
	for _, b := range []string{"2 to 8", "9 to 16", "17 to 32", "33 and more"} {
		t.Logf("decode by answer length, %s tokens (%d): %s", b, len(byTokens[b]), dist(byTokens[b]))
	}
	// the short-answer choice: worst error with no token floor, by answer
	// length, with (n-1) and with (n-2) after a "stop"
	for _, lo := range []int{2, 4, 8, 16, 32} {
		var raw, stop []float64
		for _, s := range ss {
			d := replayTimed(t, s)
			if d.rawDecode > 0 && d.reportedDec > 0 && d.out >= lo && d.out < 2*lo {
				raw, stop = append(raw, d.rawDecode/d.reportedDec-1), append(stop, d.stopDecode/d.reportedDec-1)
			}
		}
		t.Logf("no token floor, %d to %d tokens (%d): (n-1) %s; (n-2) after stop %s", lo, 2*lo-1, len(raw), dist(raw), dist(stop))
	}
	t.Logf("alternative decode completion/(last-first), streams over %d tokens (%d): %s", longStream, len(altLong), dist(altLong))
	t.Logf("alternative decode completion/(last-first), shorter streams (%d): %s", len(altShort), dist(altShort))
	t.Logf("alternative prefill prompt/(first-sent), cached tokens counted as read, over reported (%d): %s", len(altPrefillRatio), distRatio(altPrefillRatio))
	if len(long) < 20 {
		t.Fatalf("only %d long streams", len(long))
	}
	if len(prefillRatio) < 10 { // 19 in the recording: the prefill check must not pass empty
		t.Fatalf("only %d streams compared on prefill", len(prefillRatio))
	}
	for _, e := range long {
		if math.Abs(e) > decodeTolerance {
			t.Errorf("a long stream's derived decode is %+.1f%% off the reported one (tolerance %.0f%%)", 100*e, 100*decodeTolerance)
		}
	}
}

func dist(v []float64) string {
	if len(v) == 0 {
		return "none"
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	q := func(p float64) float64 { return 100 * s[int(math.Round(p*float64(len(s)-1)))] }
	return fmt.Sprintf("min %+.1f%%, p10 %+.1f%%, median %+.1f%%, p90 %+.1f%%, max %+.1f%%", q(0), q(0.1), q(0.5), q(0.9), q(1))
}

func distRatio(v []float64) string {
	if len(v) == 0 {
		return "none"
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	q := func(p float64) float64 { return s[int(math.Round(p*float64(len(s)-1)))] }
	return fmt.Sprintf("min %.2f, p10 %.2f, median %.2f, p90 %.2f, max %.2f", q(0), q(0.1), q(0.5), q(0.9), q(1))
}
