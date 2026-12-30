package script

import (
	"reflect"
	"testing"
)

func TestStrings(t *testing.T) {
	src := "\"\"\"doc a\"\"\"\nload(\"@e//l.star\", \"f\")\n# not \"this\"\ndef plan(req, fleet):\n    return f(\"b\\x2ec\", x = r'd\\e', y = {\"k\": [b\"g\"]}, z = 5)\n"
	got, err := Strings(src)
	want := []TextString{{"doc a", 1}, {"@e//l.star", 2}, {"b.c", 5}, {`d\e`, 5}, {"k", 5}, {"g", 5}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v %v, want %v", got, err, want)
	}
	if _, err := Strings("def ("); err == nil {
		t.Fatal("a script that does not parse")
	}
}
