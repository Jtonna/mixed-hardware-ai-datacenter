package placeholder

import (
	"errors"
	"strings"
	"testing"
)

func vals() Values {
	return Values{Port: "50100", Bind: "192.0.2.10", Models: "/models", Key: "k-0123456789abcdef", KeyFile: "/run/potluck/launch/ln-1.key",
		EngineDir: "/data/programs/engines/e/b/files",
		FilePath:  func(rel string) (string, error) { return "/models/" + rel, nil }}
}

func TestExpandEveryPlaceholder(t *testing.T) {
	cases := map[string]string{
		"--port={port}":                   "--port=50100",
		"{bind}:{port}":                   "192.0.2.10:50100",
		"{models}":                        "/models",
		"--api-key={key}":                 "--api-key=k-0123456789abcdef",
		"--api-key-file={keyfile}":        "--api-key-file=/run/potluck/launch/ln-1.key",
		"{engine_dir}/lib":                "/data/programs/engines/e/b/files/lib",
		"-m {file:sub/a.gguf}":            "-m /models/sub/a.gguf",
		"plain":                           "plain",
		`{"json": {"a": 1}}`:              `{"json": {"a": 1}}`, // not a placeholder: left as it is
		"{}":                              "{}",
		"{port}{port}":                    "5010050100",
		"--x={file:a.gguf},{file:b.gguf}": "--x=/models/a.gguf,/models/b.gguf",
	}
	for in, want := range cases {
		got, err := Expand(in, vals(), false)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestRedactKey(t *testing.T) {
	got, err := Expand("--api-key={key} --port={port}", vals(), true)
	if err != nil || got != "--api-key={key} --port=50100" {
		t.Fatalf("%q %v", got, err)
	}
	if strings.Contains(got, vals().Key) {
		t.Fatal("key in redacted text")
	}
}

func TestUnknownAndMisused(t *testing.T) {
	for _, in := range []string{"{nope}", "{addr:host}", "{port:1}", "{file:}", "{file}", "{engine_dir:x}"} {
		if _, err := Expand(in, vals(), false); err == nil {
			t.Errorf("%q: no error", in)
		}
		if _, err := Scan(in); err == nil {
			t.Errorf("Scan %q: no error", in)
		}
	}
	_, err := Scan("{addr:host}")
	var pe *Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Why, "scheduler") {
		t.Fatalf("%v", err)
	}
	if err := Check([]string{"ok", "{port}"}, map[string]string{"A": "{bogus}"}); err == nil || !strings.Contains(err.Error(), "env A") {
		t.Fatalf("%v", err)
	}
}

func TestMissingValues(t *testing.T) {
	v := vals()
	v.Key, v.KeyFile, v.Models, v.FilePath, v.EngineDir = "", "", "", nil, ""
	v.ModelsWhy, v.EngineWhy = "no model sources", "a container launch has no engine folder"
	for in, outside := range map[string]bool{"{key}": false, "{keyfile}": false, "{models}": true, "{file:a.gguf}": true, "{engine_dir}": false} {
		_, err := Expand(in, v, false)
		var pe *Error
		if !errors.As(err, &pe) || pe.Outside != outside {
			t.Errorf("%q: %v (outside %v)", in, err, outside)
		}
	}
	v = vals()
	v.FilePath = func(rel string) (string, error) { return "", errors.New("leaves models_dir") }
	_, err := Expand("{file:../x}", v, false)
	var pe *Error
	if !errors.As(err, &pe) || !pe.Outside {
		t.Fatalf("%v", err)
	}
}

func TestScanUsed(t *testing.T) {
	u, err := Scan("{key} {keyfile} {file:a} {file:b/c}")
	if err != nil || !u.Key || !u.KeyFile || strings.Join(u.Files, ",") != "a,b/c" {
		t.Fatalf("%+v %v", u, err)
	}
}
