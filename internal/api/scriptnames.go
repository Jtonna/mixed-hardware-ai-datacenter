package api

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/modelpath"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// What a kind: script profile uses, for the removals of a model file and of
// an engine build. Core does not know what a profile's options mean, so it
// looks in two places:
//
//   - what was planned: the files an instance's or a queued request's plan
//     names (recorded when the script ran);
//   - what is written: every option (name and value) and every string of the
//     script's text (scriptNames), which needs no run and so also holds for
//     a profile that was never planned.
//
// Not seen while nothing of the profile is planned: a name the script puts
// together when it runs, and a file it finds from another file's name.

// interruptOverridesScriptNames is the DECISION POINT of a model delete
// with interrupt: whether it goes on although a script profile still names
// the file in its options or text. false: refused, the profile must be
// changed or deleted first (unloading does not end that use, and the profile
// is not taken out with the file as a kind: llama profile is). true: the
// delete goes on and leaves the profile, whose next load is refused.
const interruptOverridesScriptNames = false

// nameRune: r is part of a name, so a name beside it is a piece of a longer
// one. A dot counts only with a name rune after it (hasName).
func nameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_' || r == '-' || r == '+' || r == '.'
}

// hasName reports whether text holds name as a whole token: before it is
// the start of the text or a rune that is not part of a name, and after it
// the end or such a rune; dots after it end a sentence unless a name rune
// follows them. A slash is not part of a name, so a whole path segment counts;
// with last only the last segment does ("w.bin/x" names a folder). Case
// counts.
func hasName(text, name string, last bool) bool {
	if name == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		i += from
		if before, _ := utf8.DecodeLastRuneInString(text[:i]); i == 0 || !nameRune(before) {
			rest := text[i+len(name):]
			after, n := utf8.DecodeRuneInString(strings.TrimLeft(rest, "."))
			if n == 0 || !nameRune(after) && !(last && (after == '/' || after == '\\')) {
				return true
			}
		}
		_, n := utf8.DecodeRuneInString(text[i:])
		from = i + n
	}
}

// scriptNames says where profile p (kind script) writes a text that names
// accepts, "" when nowhere: its options first (name, then value; sorted),
// then its script. line is the script's line, 0 for an option. A script that
// does not parse is read as one text.
func scriptNames(p *core.Profile, names func(text string) bool) (where string, line int) {
	keys := make([]string, 0, len(p.Options))
	for k := range p.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if names(k) || names(p.Options[k]) {
			return "option " + k, 0
		}
	}
	texts, err := script.Strings(p.Script)
	if err != nil {
		if names(p.Script) {
			return "its script", 0
		}
		return "", 0
	}
	for _, t := range texts {
		if names(t.Text) {
			return fmt.Sprintf("its script, line %d", t.Line), t.Line
		}
	}
	return "", 0
}

// modelFileUse is one file of the models folder and what reaches it.
type modelFileUse struct {
	root, file string
	info       os.FileInfo // nil: not there
}

func (s *Server) modelFileUse(file string) modelFileUse {
	u := modelFileUse{root: s.modelDir().Root, file: file}
	if u.root != "" {
		if fi, err := os.Stat(filepath.Join(u.root, file)); err == nil {
			u.info = fi
		}
	}
	return u
}

// at is the file rel leads to in the models folder, nil when it is no such
// path or nothing is there. rel may start with "./".
func (u modelFileUse) at(rel string) os.FileInfo {
	rel = strings.TrimPrefix(rel, "./")
	if u.root == "" || modelpath.Check(rel) != nil {
		return nil
	}
	fi, err := os.Stat(filepath.Join(u.root, filepath.FromSlash(rel)))
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	return fi
}

// reachedBy: the catalog path rel is the file, by its name, another path or
// a link.
func (u modelFileUse) reachedBy(rel string) bool {
	if path.Clean(rel) == u.file {
		return true
	}
	fi := u.at(rel)
	return fi != nil && u.info != nil && os.SameFile(fi, u.info)
}

// namedIn: a text written in a profile names the file. A text that as a
// whole is the path of a file in the models folder names that file and no
// other; else it names the file when it holds its name as a whole token or
// a path's last segment, whatever the folder before it (a node may keep the
// models elsewhere).
func (u modelFileUse) namedIn(text string) bool {
	text = strings.TrimSpace(text)
	if u.reachedBy(text) {
		return true
	}
	if u.at(text) != nil {
		return false
	}
	return hasName(text, u.file, true)
}

func (u modelFileUse) anyOf(files []string) bool {
	for _, f := range files {
		if u.reachedBy(f) {
			return true
		}
	}
	return false
}

// instanceOnFile: instance i uses the file: its profile is one of profiles,
// its model file is the file, or its script's plan names it.
func instanceOnFile(u modelFileUse, i scheduler.InstanceStatus, profiles map[string]*config.ProfileSpec) bool {
	if _, mine := profiles[i.Profile]; mine || i.ModelFile == u.file {
		return true
	}
	return i.Script != nil && u.anyOf(i.Script.Files)
}

// queuedOnFile is the profiles whose queued request's plan names the file.
func (s *Server) queuedOnFile(ctx context.Context, u modelFileUse) (map[string]bool, error) {
	plans, err := s.sched.QueuedFiles(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for name, files := range plans {
		if u.anyOf(files) {
			out[name] = true
		}
	}
	return out, nil
}

// scriptsNamingFile says which kind: script profiles name the file in their
// options or script, sorted by profile.
func (s *Server) scriptsNamingFile(file string) []string {
	u := s.modelFileUse(file)
	var out []string
	for _, p := range s.scriptProfiles() {
		if where, _ := scriptNames(p, u.namedIn); where != "" {
			out = append(out, fmt.Sprintf("script profile %s names it (%s)", p.Name, where))
		}
	}
	return out
}

// scriptProfiles is the committed configuration's kind: script profiles,
// sorted by name.
func (s *Server) scriptProfiles() []*core.Profile {
	cfg, _ := s.committedConfig()
	var out []*core.Profile
	for _, p := range cfg.Profiles {
		if p != nil && p.Kind == core.KindScript {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// scriptsNamingBuild is the kind: script profiles that name build ref in
// their options or script and whose script, or a library it loads, names the
// engine or may (lastBuildUses says what counts). A profile whose engines
// field pins the engine runs the pinned build only, which is a use the
// scheduler names.
func (s *Server) scriptsNamingBuild(ref enginestore.Ref) []engineUse {
	var out []engineUse
	for _, p := range s.scriptProfiles() {
		if _, pinned := p.Engines[ref.Engine]; pinned {
			continue
		}
		where, line := scriptNames(p, func(text string) bool { return hasName(text, ref.Build, false) })
		if where == "" {
			continue
		}
		mayUse := false
		for _, u := range lastBuildUses(map[string]*core.Profile{p.Name: p}, ref, s.opts.Engines.List()) {
			mayUse = mayUse || u.Profile != "" // a registered engine names no profile
		}
		if !mayUse {
			continue
		}
		stage, _ := config.EffectiveStage(p)
		out = append(out, engineUse{Kind: useScriptMention, Profile: p.Name, Stage: string(stage), Line: line,
			Message: fmt.Sprintf("profile %s (stage %s): it names build %s (%s); change that, or delete the profile", p.Name, stage, ref.Build, where)})
	}
	return out
}
