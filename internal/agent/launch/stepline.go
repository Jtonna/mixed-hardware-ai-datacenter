package launch

import (
	"context"
	"log/slog"
	"regexp"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/logschema"
)

// loadStepMsg is the message of the agent's own step of a load: the engine
// set of a launch is on this node, or could not be had. The scheduler logs
// the other steps with the same message and field names; the launch id ties
// them together.
//
// Never in the line: commands, keys, environment values, addresses, machine
// names, paths, the text of an HTTP answer.
const loadStepMsg = "load step"

// maxStepReason bounds the line's reason, in characters.
const maxStepReason = 300

// logProgramsStep writes the line for launch id: what Acquire answered for
// the engine set, and how long it took.
func (m *Manager) logProgramsStep(id, engine, build string, bytes int64, fetched bool, took time.Duration, err error) {
	level, outcome, programs := slog.LevelInfo, "ok", "held"
	if fetched {
		programs = "fetched"
	}
	if err != nil {
		level, outcome = slog.LevelWarn, "failed"
	}
	attrs := []any{"step", "programs", "launch_id", id, "outcome", outcome, "took_s", secs(took)}
	if err != nil {
		attrs = append(attrs, "reason", stepReason(err))
	}
	attrs = append(attrs, "programs", programs, "engine", engine, "build", build)
	if err == nil {
		attrs = append(attrs, "bytes", bytes)
	}
	m.log.Log(context.Background(), level, loadStepMsg, attrs...)
}

// What the error of a failed fetch can quote beside the reason: the machine
// it went to (the URL, and the name that was looked up; addresses are
// HideDetail's), what an HTTP answer said after its status, and a path, from
// its first slash to the colon that ends it (folder names can have spaces).
// The answer to the launch request has the whole text.
var (
	urlRE    = regexp.MustCompile(`\bhttps?://[^\s"]*`)
	lookupRE = regexp.MustCompile(`\blookup [^\s:]+(?: on [^\s]+:\d+)?`)
	answerRE = regexp.MustCompile(`(?s)\b(HTTP \d{3})\b.*`)
	pathRE   = regexp.MustCompile(`(^|[\s"'(=])/[^:"]*`)
)

func stepReason(err error) string {
	s := answerRE.ReplaceAllString(err.Error(), "$1")
	s = urlRE.ReplaceAllString(s, logschema.HiddenAddress)
	s = lookupRE.ReplaceAllString(s, "lookup "+logschema.HiddenAddress)
	s = pathRE.ReplaceAllString(s, "$1[path]")
	s = logschema.HideDetail(s)
	if r := []rune(s); len(r) > maxStepReason {
		s = string(r[:maxStepReason])
	}
	return s
}
