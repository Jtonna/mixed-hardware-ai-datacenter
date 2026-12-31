package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
)

// refusal is a profile the script path cannot express.
type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, a ...any) error { return refusal{fmt.Sprintf(format, a...)} }

func short(build string) string {
	if len(build) > 12 {
		return build[:12]
	}
	return build
}

func canon(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// bodyHash is the sha256 of a profile body as canonical JSON.
func bodyHash(p map[string]any) string {
	b, _ := json.Marshal(canon(p)) // map keys sorted
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func kindOf(p map[string]any) string {
	if k := str(p["kind"]); k != "" {
		return k
	}
	return "llama"
}

// appendRecord adds one line, r, to a model test file.
func appendRecord(file string, r any) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func readJSON(file string, v any) error {
	if file == "" {
		return fmt.Errorf("a file is required")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %v", file, err)
	}
	return nil
}
