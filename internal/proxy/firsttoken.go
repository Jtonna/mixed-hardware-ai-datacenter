package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

// The request log's first token (issue #31). In an event stream it is the
// first data event that carries generated text, in one of the shapes below
// (the recognised shapes are the contract):
//
//   - OpenAI chat and completions: a choice's delta with content,
//     reasoning_content, reasoning, tool_calls, the legacy function_call,
//     refusal or audio; a completion choice's text.
//   - The Responses API: a "response.*.delta" event with a delta, or a
//     partial image.
//   - Anthropic messages: a content_block_delta with text, thinking or
//     partial_json.
//   - llama-server's native completion: content.
//   - Ollama: message.content, thinking or tool_calls; or response.
//   - Audio and images: speech.audio.delta and transcript.text.delta,
//     image_generation and image_edit partial and completed images.
//
// A comment line (":", the keep-alive a model server sends while it reads
// a long prompt), a role-only event, a prompt progress event, an error
// event, an event that only ends the answer (finish or stop reason, usage)
// or "[DONE]" is not a token. A model server that has not produced a
// token yet has sent no token: the time before it is the prompt's.
//
// A stream with data events but none of a recognised shape (another
// engine's events) gets, once it ends or has sent unrecognisedAfter of
// them, the time of its first data event instead, marked as such
// (Live.FirstTokenIsFirstData): never a comment's time. A recognised
// stream that ends with no generated text (an empty answer, an error) gets
// no first token at all.
//
// For a JSON answer (not a stream) the first body byte is the first token:
// the whole answer comes at once.

// maxScanLine bounds the line held while looking for the first token; a
// longer line is skipped (a data line skipped so counts as an event of no
// recognised shape).
const maxScanLine = 1 << 20

// unrecognisedAfter is how many data events of no recognised shape, with
// none recognised, make the first of them stand in for the first token
// while the stream still runs (so the live row gets a decode rate).
const unrecognisedAfter = 8

// jsonValid is json.Valid; a test counts the bytes the scanner checks
// (TestTokenScanLinearWork).
var jsonValid = json.Valid

// eventKind is what one data event is to the first-token rule.
type eventKind int

const (
	eventNone    eventKind = iota // "[DONE]"
	eventToken                    // carries generated text
	eventOther                    // a recognised shape, no generated text
	eventUnknown                  // no recognised shape
)

// scanResult is what one piece of a stream held.
type scanResult struct {
	token     bool // a token event ended in it
	firstData bool // the stream's first data event ended in it
	fromData  bool // the first data event now stands in for the first token
	// last: a generated token ended in it (a token event; in a stream of
	// no recognised shape, a data event). Set only by a scan with every
	// set (derived rates: the decode interval ends at the last one).
	last bool
}

// tokenScan finds the first token event in a stream read in pieces. It
// keeps the unfinished last line of a read until the next one completes
// it, and the data lines of an event split over several (SSE joins them
// with a line end). Lines end in LF, CRLF or CR. Once the token is found
// it holds nothing.
type tokenScan struct {
	line      []byte
	skipping  bool // the current line went over maxScanLine
	skipData  bool // ... and it was a data line
	cr        bool // the last line ended in CR: an LF right after it ends nothing
	data      []byte
	dataLines bool // data holds an event's data lines not complete alone
	dataSkip  bool // a data line of the current event was skipped
	sawData   bool
	known     bool // a recognised event was seen
	unknown   int  // data events of no recognised shape
	done      bool // the token or its stand-in is set: nothing more to do
	// every keeps the scan going after the first token, to report each
	// later one (scanResult.last); found is set once the first token or
	// its stand-in is.
	every bool
	found bool
	// tokens: a real token event was seen (not the stand-in). After one,
	// an event of no recognised shape is not a token (a usage or metrics
	// event with no choices, in a stream with no role chunk).
	tokens bool
}

// feed reads one piece of the stream.
func (s *tokenScan) feed(p []byte) (r scanResult) {
	for len(p) > 0 && !s.done {
		if s.cr && p[0] == '\n' {
			s.cr, p = false, p[1:]
			continue
		}
		s.cr = false
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			s.hold(p)
			return r
		}
		s.hold(p[:i])
		s.cr, p = p[i] == '\r', p[i+1:]
		s.endLine(&r)
	}
	return r
}

// finish ends the stream: a last line with no line end and an event with
// no blank line after it still count; then a stream of only unrecognised
// events gets its stand-in.
func (s *tokenScan) finish() (r scanResult) {
	if s.done {
		return r
	}
	if len(s.line) > 0 || s.skipping {
		s.endLine(&r)
	}
	if !s.done {
		s.endEvent(&r)
	}
	if !s.done && !s.found && !s.known && s.unknown > 0 {
		r.fromData, s.done = true, true
	}
	s.line, s.data, s.done = nil, nil, true
	return r
}

func (s *tokenScan) hold(p []byte) {
	if s.skipping {
		return
	}
	if len(s.line)+len(p) > maxScanLine {
		var head [5]byte
		n := copy(head[:], s.line)
		copy(head[n:], p)
		s.skipData = string(head[:]) == "data:"
		s.line, s.skipping = s.line[:0], true
		return
	}
	s.line = append(s.line, p...)
}

// endLine reads the line held.
func (s *tokenScan) endLine(r *scanResult) {
	line, skipped, skippedData := s.line, s.skipping, s.skipData
	s.line, s.skipping, s.skipData = s.line[:0], false, false
	switch {
	case skipped:
		if skippedData {
			s.dataSkip = true
		}
	case len(line) == 0:
		s.endEvent(r)
	case bytes.HasPrefix(line, []byte("data:")):
		payload := bytes.TrimSpace(line[len("data:"):])
		if s.dataSkip {
			return // the event already went over maxScanLine
		}
		if s.dataLines {
			// Joined, and read once at the event's end (endEvent), as SSE
			// reads an event: checking the joined data after every line
			// would cost the square of the event's size (PR #42 review).
			s.data = append(append(s.data, '\n'), payload...)
			if len(s.data) > maxScanLine {
				s.data, s.dataLines, s.dataSkip = s.data[:0], false, true
			}
			return
		}
		k, complete := classifyLine(payload)
		if !complete {
			s.data, s.dataLines = append(s.data[:0], payload...), true
			return
		}
		s.event(k, r)
	}
	// a comment, event:, id: or retry: line is nothing
}

// endEvent: a blank line (or the stream's end) ends the current event. Its
// data lines, joined, are read once here: a whole JSON value is classified,
// anything else (or an event over maxScanLine) is one unrecognised event.
func (s *tokenScan) endEvent(r *scanResult) {
	switch {
	case s.dataSkip:
		s.event(eventUnknown, r)
	case s.dataLines && jsonValid(s.data):
		s.event(classify(s.data), r)
	case s.dataLines:
		s.event(eventUnknown, r)
	}
	s.data, s.dataLines, s.dataSkip = s.data[:0], false, false
}

func (s *tokenScan) event(k eventKind, r *scanResult) {
	if s.done || k == eventNone {
		return
	}
	if !s.sawData {
		s.sawData, r.firstData = true, true
	}
	switch k {
	case eventToken:
		r.token, r.last = r.token || !s.found, r.last || s.every
		s.found, s.tokens = true, true
		s.stop()
	case eventOther:
		s.known = true
	case eventUnknown:
		s.unknown++
		// in a stream of no recognised shape every data event counts as
		// the last token; once a real token was seen, none does
		r.last = r.last || s.every && !s.known && !s.tokens
		if !s.found && !s.known && s.unknown >= unrecognisedAfter {
			r.fromData, s.found = true, true
			s.stop()
		}
	}
}

// stop ends the scan once the first token is set, unless it reports
// every token.
func (s *tokenScan) stop() {
	if !s.every {
		s.done = true
		s.line, s.data = nil, nil
	}
}

// classifyLine classifies the payload of one data line; complete is false
// for the start of a JSON object that the event's next data lines finish.
func classifyLine(payload []byte) (eventKind, bool) {
	if len(payload) > 0 && payload[0] == '{' && !jsonValid(payload) {
		return eventUnknown, false
	}
	return classify(payload), true
}

// recognised event types with no generated text.
var otherTypes = map[string]bool{
	"message_start": true, "message_delta": true, "message_stop": true, "ping": true, "error": true,
	"content_block_start": true, "content_block_stop": true,
	"speech.audio.done": true, "transcript.text.done": true,
}

// classify says what one event's data is.
func classify(data []byte) eventKind {
	if string(data) == "[DONE]" {
		return eventNone
	}
	if len(data) == 0 || data[0] != '{' {
		return eventUnknown
	}
	var ev struct {
		Type    *string `json:"type"`
		Choices *[]struct {
			Delta *struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				Reasoning        json.RawMessage `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
				FunctionCall     json.RawMessage `json:"function_call"`
				Refusal          json.RawMessage `json:"refusal"`
				Audio            json.RawMessage `json:"audio"`
			} `json:"delta"`
			Text json.RawMessage `json:"text"` // completions
		} `json:"choices"`
		Delta          json.RawMessage `json:"delta"`
		Content        json.RawMessage `json:"content"`
		Message        json.RawMessage `json:"message"`
		Response       json.RawMessage `json:"response"`
		Done           json.RawMessage `json:"done"`
		Audio          json.RawMessage `json:"audio"`
		B64JSON        json.RawMessage `json:"b64_json"`
		PartialImage   json.RawMessage `json:"partial_image_b64"`
		Error          json.RawMessage `json:"error"`
		PromptProgress json.RawMessage `json:"prompt_progress"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return eventUnknown
	}
	token := func(b bool) eventKind {
		if b {
			return eventToken
		}
		return eventOther
	}
	switch {
	case ev.Choices != nil:
		for _, c := range *ev.Choices {
			if d := c.Delta; d != nil && (filled(d.Content) || filled(d.ReasoningContent) || filled(d.Reasoning) ||
				filled(d.ToolCalls) || filled(d.FunctionCall) || filled(d.Refusal) || filled(d.Audio)) {
				return eventToken
			}
			if filled(c.Text) {
				return eventToken
			}
		}
		return eventOther
	case ev.Type != nil:
		t := *ev.Type
		switch {
		case t == "content_block_delta": // Anthropic
			var d struct {
				Text        json.RawMessage `json:"text"`
				Thinking    json.RawMessage `json:"thinking"`
				PartialJSON json.RawMessage `json:"partial_json"`
			}
			json.Unmarshal(ev.Delta, &d)
			return token(filled(d.Text) || filled(d.Thinking) || filled(d.PartialJSON))
		case otherTypes[t]:
			return eventOther
		case t == "speech.audio.delta":
			return token(filled(ev.Audio))
		case t == "transcript.text.delta":
			return token(filled(ev.Delta))
		case strings.HasPrefix(t, "image_generation.") || strings.HasPrefix(t, "image_edit."):
			return token(filled(ev.B64JSON))
		case strings.HasPrefix(t, "response."):
			if strings.HasSuffix(t, ".partial_image") {
				return token(filled(ev.PartialImage))
			}
			return token(strings.HasSuffix(t, ".delta") && filled(ev.Delta))
		case filled(ev.Delta): // another typed delta event
			return eventToken
		}
		return eventUnknown
	case ev.Error != nil:
		return eventOther
	case ev.Message != nil && ev.Done != nil: // Ollama chat
		var m struct {
			Content   json.RawMessage `json:"content"`
			Thinking  json.RawMessage `json:"thinking"`
			ToolCalls json.RawMessage `json:"tool_calls"`
		}
		json.Unmarshal(ev.Message, &m)
		return token(filled(m.Content) || filled(m.Thinking) || filled(m.ToolCalls))
	case ev.Response != nil && ev.Done != nil: // Ollama generate
		return token(text(ev.Response))
	case ev.Content != nil: // llama-server's native completion
		return token(text(ev.Content) || textParts(ev.Content))
	case ev.PromptProgress != nil:
		return eventOther
	}
	return eventUnknown
}

// filled: a JSON value that holds something (not absent, null, "", [] or {}).
func filled(v json.RawMessage) bool {
	switch string(bytes.TrimSpace(v)) {
	case "", "null", `""`, "[]", "{}":
		return false
	}
	return true
}

// text: a JSON string that is not empty.
func text(v json.RawMessage) bool {
	v = bytes.TrimSpace(v)
	return len(v) > 2 && v[0] == '"'
}

// textParts: an array of parts one of which has text.
func textParts(v json.RawMessage) bool {
	var parts []struct {
		Text json.RawMessage `json:"text"`
	}
	if json.Unmarshal(v, &parts) != nil {
		return false
	}
	for _, p := range parts {
		if text(p.Text) {
			return true
		}
	}
	return false
}
