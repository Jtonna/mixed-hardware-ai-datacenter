package benchspec

import (
	"encoding/json"
	"strings"
	"testing"
)

// A stored definition with the cold option is read; a write of it is refused.
func TestColdIsReadAndRefusedOnWrite(t *testing.T) {
	b, err := ParseBenchmarkJSON([]byte(`{"id":"a","profile":"p","phases":[{"type":"load","cold":true},{"type":"load"},{"type":"unload"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !b.Phases[0].EvictsCache() || b.Phases[1].EvictsCache() {
		t.Fatalf("%+v", b.Phases)
	}
	back, err := json.Marshal(b)
	if err != nil || !strings.Contains(string(back), `"cold":true`) {
		t.Fatalf("%s %v", back, err)
	}
	for _, typ := range []string{"load", "unload"} {
		err = validate(t, `{"id":"a","profile":"p","phases":[{"type":"`+typ+`","cold":true}]}`)
		if err == nil || !strings.Contains(err.Error(), "cold: not supported any more (Potluck does not empty file caches)") || strings.Contains(err.Error(), "does not belong") {
			t.Fatalf("%s: %v", typ, err)
		}
	}
}

func TestSchemaDescribesEvictOthersAndTheTemplate(t *testing.T) {
	d := Schema()
	for _, p := range d.PhaseTypes {
		for _, o := range p.Options {
			if o.Name == "cold" {
				t.Fatalf("%s still offers cold", p.Type)
			}
		}
	}
	names := []string{}
	for _, o := range d.Suite {
		names = append(names, o.Name)
		if o.Description == "" {
			t.Errorf("%+v", o)
		}
	}
	if strings.Join(names, ",") != "stop_on_failure,cooldown_s,only_when_idle,idle_wait_s,evict_others" {
		t.Fatalf("%v", names)
	}
	tp, ok := TemplateByID(TemplateColdReload)
	if !ok || tp.Name != "Cold, reload, loaded" {
		t.Fatalf("%+v", tp)
	}
	b, err := ParseBenchmarkJSON(tp.Benchmark)
	if err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, p := range b.Phases {
		s := p.Type
		if p.Label != "" {
			s += "(" + p.Label + ")"
		}
		if p.Cold != nil {
			s += "+cold"
		}
		shape = append(shape, s)
	}
	if got := strings.Join(shape, " "); got != "load(cold load) warmup(first generation) requests(loaded) unload load(reload) requests(after the reload) unload" {
		t.Fatalf("%s", got)
	}
}

func TestEvictOthersSuiteOption(t *testing.T) {
	s, err := ParseSuiteJSON([]byte(`{"id":"s","benchmarks":["a"],"evict_others":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if !s.EvictsOthers() || !s.WaitsForIdle() {
		t.Fatal("evict_others true, only_when_idle default true")
	}
	s2, _ := ParseSuiteJSON([]byte(`{"id":"s","benchmarks":["a"]}`))
	if s2.EvictsOthers() {
		t.Fatal("default false")
	}
	b, _ := json.Marshal(s2)
	if strings.Contains(string(b), "evict_others") {
		t.Fatalf("%s", b)
	}
}
