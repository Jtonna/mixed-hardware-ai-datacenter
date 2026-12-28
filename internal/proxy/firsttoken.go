package proxy

import (
	"bytes"
	"encoding/json"
)

// The request log's first token (issue #31). In an event stream it is the
// first data event that carries generated text: content, reasoning, a tool
// call or a refusal. A comment line (":", the keep-alive a model server
// sends while it reads a long prompt), a role-only event, a prompt
// progress event, an error event or "[DONE]" is not a token. A model
// server that has not produced a token yet has sent no token: the time
// before it is the prompt's.
//
// For a JSON answer (not a stream) the first body byte is the first token:
// the whole answer comes at once.

// maxScanLine bounds the line held while looking for the first token; a
// longer line is skipped (the next event is looked at instead).
const maxScanLine = 1 << 20

// tokenScan finds the first token event in a stream read in pieces. It
// keeps the unfinished last line of a read until the next one completes
// it; once the token is found it holds nothing.
type tokenScan struct {
	line     []byte
	skipping bool // the current line went over maxScanLine
}

// feed reads one piece of the stream and reports whether a token event
// ended in it.
func (s *tokenScan) feed(p []byte) bool {
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.hold(p)
			return false
		}
		s.hold(p[:i])
		line := s.line
		s.line, p = s.line[:0], p[i+1:]
		skipped := s.skipping
		s.skipping = false
		if !skipped && tokenEvent(line) {
			s.line = nil
			return true
		}
	}
	return false
}

func (s *tokenScan) hold(p []byte) {
	if s.skipping {
		return
	}
	if len(s.line)+len(p) > maxScanLine {
		s.line, s.skipping = s.line[:0], true
		return
	}
	s.line = append(s.line, p...)
}

// tokenEvent: line is an SSE data line whose JSON carries generated text.
func tokenEvent(line []byte) bool {
	line = bytes.TrimSuffix(line, []byte("\r"))
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return false // a comment, event:, id:, retry: or blank line
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return false // [DONE], or not JSON
	}
	var ev struct {
		Choices []struct {
			Delta *struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				Reasoning        json.RawMessage `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
				Refusal          json.RawMessage `json:"refusal"`
			} `json:"delta"`
			Text json.RawMessage `json:"text"` // completions
		} `json:"choices"`
		// Event shapes without choices: the Responses API's and
		// Anthropic's "delta", a native completion stream's "content".
		Delta   json.RawMessage `json:"delta"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	for _, c := range ev.Choices {
		if d := c.Delta; d != nil && (filled(d.Content) || filled(d.ReasoningContent) || filled(d.Reasoning) || filled(d.ToolCalls) || filled(d.Refusal)) {
			return true
		}
		if filled(c.Text) {
			return true
		}
	}
	return filled(ev.Delta) || filled(ev.Content)
}

// filled: a JSON value that holds something (not absent, null, "", [] or {}).
func filled(v json.RawMessage) bool {
	switch string(bytes.TrimSpace(v)) {
	case "", "null", `""`, "[]", "{}":
		return false
	}
	return true
}
