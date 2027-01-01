package config

import (
	"fmt"
	"strings"
)

// Settings that name a program can only be set in the start configuration:
// the flags and the environment the scheduler is started with (Bootstrap).
// Build takes their value from there and never from the document, so nothing
// that writes a document (a settings write, an import, a rollback, an older
// stored revision) changes it. Everything else about them follows from this
// one list.
type startOnlySetting struct {
	key string
	// value is the value in force with a start configuration.
	value func(Bootstrap) string
	// how says where the value comes from, as the end of a sentence about
	// the setting.
	how string
}

var startOnly = []startOnlySetting{
	{"local_probe_cmd", Bootstrap.localProbeCmd, "can only be set in the start configuration of the scheduler (LLM_SCHEDULER_LOCAL_PROBE_CMD or --local-probe-cmd)"},
	{"server_bin", Bootstrap.serverBin, "can only be set in the start configuration of the scheduler, and this version has no option for it: the built-in value is used"},
}

// localProbeCmd is the start configuration's probe command; the built-in one
// when it names none.
func (b Bootstrap) localProbeCmd() string {
	if b.LocalProbeCmd != nil {
		return strings.TrimSpace(*b.LocalProbeCmd)
	}
	return DefaultLocalProbeCmd
}

func (b Bootstrap) serverBin() string { return DefaultServerBin }

func startOnlyByKey(scope, key string) *startOnlySetting {
	if scope != ScopeSettings {
		return nil
	}
	for i := range startOnly {
		if startOnly[i].key == key {
			return &startOnly[i]
		}
	}
	return nil
}

// StartOnly says whether a setting can only be set in the start configuration.
func StartOnly(scope, key string) bool { return startOnlyByKey(scope, key) != nil }

// CheckStartOnly is the refusal of a write of v (nil: back to the default) to
// a start-only setting; nil when v is the value in force with b.
func CheckStartOnly(b Bootstrap, key string, v any) error {
	s := startOnlyByKey(ScopeSettings, key)
	if s == nil {
		return nil
	}
	if v == nil {
		v = s.value(Bootstrap{})
	}
	c, err := CoerceSetting(ScopeSettings, key, v)
	if err != nil {
		return err
	}
	if c != s.value(b) {
		return fmt.Errorf("%s: %s", key, s.how)
	}
	return nil
}

// TakeStartOnly takes the start-only settings out of a document, where they
// have no effect, and says for each one that held another value than the one
// in force with b that it is not used.
func TakeStartOnly(d *Document, b Bootstrap) []string {
	var notes []string
	for _, s := range startOnly {
		v, ok := d.Settings[s.key]
		if !ok {
			continue
		}
		delete(d.Settings, s.key)
		if v != nil && CheckStartOnly(b, s.key, v) != nil {
			notes = append(notes, s.note())
		}
	}
	return notes
}

func (s startOnlySetting) note() string {
	return fmt.Sprintf("settings: the configuration's value of %s is not used and is left out; the setting %s", s.key, s.how)
}
