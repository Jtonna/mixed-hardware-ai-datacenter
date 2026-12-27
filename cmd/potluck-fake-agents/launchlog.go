package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// --launch-log: every launch request a fake agent's front receives (any
// role: worker and host launches are handed on to the fake agent behind
// it) is appended to one file as a JSON line, so a test can compare the
// launches two profiles were given.

var launchLogMu sync.Mutex

// logLaunch appends {"node": node, "request": body} to path. A failure is
// printed and otherwise ignored: the log is an observation, not part of
// the launch.
func logLaunch(path, node string, body []byte) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		fmt.Fprintf(os.Stderr, "launch log: %v\n", err)
		return
	}
	line, _ := json.Marshal(struct {
		Node    string          `json:"node"`
		Request json.RawMessage `json:"request"`
	}{node, compact.Bytes()})
	launchLogMu.Lock()
	defer launchLogMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "launch log: %v\n", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "launch log: %v\n", err)
	}
}
