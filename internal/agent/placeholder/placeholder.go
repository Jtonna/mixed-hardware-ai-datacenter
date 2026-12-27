// Package placeholder expands the placeholders of a generic launch's
// arguments and environment values (agent contract 6.17).
//
// A placeholder is "{" name [":" argument] "}" where name is lower-case
// letters and '_' and the argument has no brace. Anything else in braces (a
// JSON object, "{}") is left as it is. The names the agent fills are
// {port}, {bind}, {models}, {key}, {keyfile}, {engine_dir} and
// {file:<rel>}; any other name, {addr:<role>} included (the scheduler
// expands that one before sending), is an error.
package placeholder

import (
	"fmt"
	"regexp"
	"strings"
)

// Names the agent fills.
const (
	Port      = "port"
	Bind      = "bind"
	Models    = "models"
	Key       = "key"
	KeyFile   = "keyfile"
	EngineDir = "engine_dir"
	File      = "file" // {file:<rel>}
)

var re = regexp.MustCompile(`\{([a-z][a-z_]*)(?::([^{}]*))?\}`)

// Values are what the placeholders of one launch expand to. A value the
// node cannot give is left empty with a reason in the matching Why field,
// and a placeholder that needs it is an error with that reason.
type Values struct {
	Port      string
	Bind      string
	Models    string
	ModelsWhy string // why {models} and {file:...} cannot be filled
	Key       string
	KeyFile   string
	KeyWhy    string // why {key} and {keyfile} cannot be filled
	EngineDir string
	EngineWhy string // why {engine_dir} cannot be filled
	// FilePath resolves {file:<rel>} to the path the process sees; nil
	// with ModelsWhy set means none can be.
	FilePath func(rel string) (string, error)
}

// Error is an expansion failure: the placeholder and why.
type Error struct {
	Placeholder string
	Why         string
	// Outside is true when the failure is a model file outside the node's
	// model sources (file_outside_sources), not a placeholder problem.
	Outside bool
}

func (e *Error) Error() string { return e.Placeholder + ": " + e.Why }

// Used records which placeholders a text names.
type Used struct {
	Key, KeyFile bool
	Files        []string // the {file:<rel>} arguments, in order
}

// Scan reports the placeholders s names, and the first unknown one.
func Scan(s string) (Used, error) {
	var u Used
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		name, arg := m[1], m[2]
		hasArg := strings.Contains(m[0], ":")
		switch name {
		case Port, Bind, Models, EngineDir:
		case Key:
			u.Key = true
		case KeyFile:
			u.KeyFile = true
		case File:
			if !hasArg || arg == "" {
				return u, &Error{Placeholder: m[0], Why: "{file:<rel>} needs a path"}
			}
			u.Files = append(u.Files, arg)
			continue
		default:
			why := "unknown placeholder"
			if name == "addr" {
				why = "{addr:<role>} is expanded by the scheduler, never by the agent"
			}
			return u, &Error{Placeholder: m[0], Why: why}
		}
		if hasArg {
			return u, &Error{Placeholder: m[0], Why: "{" + name + "} takes no argument"}
		}
	}
	return u, nil
}

// Expand fills every placeholder of s. With redactKey the key is written
// as "{key}" instead of its value (the text that is reported and logged).
func Expand(s string, v Values, redactKey bool) (string, error) {
	if _, err := Scan(s); err != nil {
		return "", err
	}
	var first error
	out := re.ReplaceAllStringFunc(s, func(m string) string {
		if first != nil {
			return m
		}
		sm := re.FindStringSubmatch(m)
		name, arg := sm[1], sm[2]
		fail := func(why string, outside bool) string {
			first = &Error{Placeholder: m, Why: why, Outside: outside}
			return m
		}
		switch name {
		case Port:
			return v.Port
		case Bind:
			return v.Bind
		case Models:
			if v.Models == "" {
				return fail(v.ModelsWhy, true)
			}
			return v.Models
		case Key:
			if v.Key == "" {
				return fail(firstNonEmpty(v.KeyWhy, "the launch has no api_key"), false)
			}
			if redactKey {
				return m
			}
			return v.Key
		case KeyFile:
			if v.KeyFile == "" {
				return fail(firstNonEmpty(v.KeyWhy, "the launch has no api_key"), false)
			}
			return v.KeyFile
		case EngineDir:
			if v.EngineDir == "" {
				return fail(firstNonEmpty(v.EngineWhy, "no engine folder here"), false)
			}
			return v.EngineDir
		case File:
			if v.FilePath == nil {
				return fail(firstNonEmpty(v.ModelsWhy, "this node has no model sources"), true)
			}
			p, err := v.FilePath(arg)
			if err != nil {
				return fail(err.Error(), true)
			}
			return p
		}
		return fail("unknown placeholder", false)
	})
	if first != nil {
		return "", first
	}
	return out, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Check reports the first placeholder problem of args and env without
// values (for a quick refusal).
func Check(args []string, env map[string]string) error {
	for _, a := range args {
		if _, err := Scan(a); err != nil {
			return err
		}
	}
	for k, val := range env {
		if _, err := Scan(val); err != nil {
			return fmt.Errorf("env %s: %w", k, err)
		}
	}
	return nil
}
