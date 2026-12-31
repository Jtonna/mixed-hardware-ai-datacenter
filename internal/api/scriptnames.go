package api

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
// Not seen:
//
//   - a name the script puts together when it runs, while nothing of the
//     profile is planned;
//   - a name in the text of a library file the script loads;
//   - a file the script looks at with files.stat and does not open with
//     files.path, loaded or not: a plan does not record it. The further
//     parts of a model split into several files are such files.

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

// scriptText is one text written in a kind: script profile and where: an
// option's name or value (line 0), or a string of its script.
type scriptText struct {
	text, where string
	line        int
}

// scriptTexts is every text written in profile p (kind script): its options
// first (name, then value; sorted), then its script. A script that does not
// parse is one text.
func scriptTexts(p *core.Profile) []scriptText {
	keys := make([]string, 0, len(p.Options))
	for k := range p.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []scriptText
	for _, k := range keys {
		out = append(out, scriptText{text: k, where: "option " + k}, scriptText{text: p.Options[k], where: "option " + k})
	}
	texts, err := script.Strings(p.Script)
	if err != nil {
		return append(out, scriptText{text: p.Script, where: "its script"})
	}
	for _, t := range texts {
		out = append(out, scriptText{text: t.Text, where: fmt.Sprintf("its script, line %d", t.Line), line: t.Line})
	}
	return out
}

// scriptNames says where profile p (kind script) writes a text that names
// accepts, "" when nowhere. line is the script's line, 0 for an option.
func scriptNames(p *core.Profile, names func(text string) bool) (where string, line int) {
	for _, t := range scriptTexts(p) {
		if names(t.text) {
			return t.where, t.line
		}
	}
	return "", 0
}

// modelFileUse is one file of the models folder and what reaches it.
type modelFileUse struct {
	root, file string
	info       os.FileInfo // nil: not there
	stat       func(path string) (os.FileInfo, error)
}

func (s *Server) modelFileUse(file string) modelFileUse {
	return newModelFileUse(s.modelDir().Root, file, os.Stat)
}

func newModelFileUse(root, file string, stat func(string) (os.FileInfo, error)) modelFileUse {
	u := modelFileUse{root: root, file: file, stat: stat}
	if u.root != "" {
		if fi, err := stat(filepath.Join(u.root, file)); err == nil {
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
	fi, err := u.stat(filepath.Join(u.root, filepath.FromSlash(rel)))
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

// scriptFileCache is what the kind: script profiles write: their texts, the
// paths among them (scriptNamed), and the files by profile as scriptFiles
// last read them.
type scriptFileCache struct {
	textsCfg *config.Config
	texts    map[string][]scriptText // profile -> its texts, under textsCfg

	named     []string
	namedRoot string // the models folder then
	namedAt   time.Time

	cfg     *config.Config
	files   string // the folder's listing then
	at      time.Time
	written map[string]map[string]bool // profile -> files
}

// scriptFilesEvery is how long the catalog's builds reuse what the script
// profiles write (another configuration or another listing is read at once):
// reading it is a parse of every script and a stat per path written there.
const scriptFilesEvery = time.Minute

// textsOf is scriptTexts of every kind: script profile of cfg, by profile;
// each script is parsed once per configuration.
func (sc *scriptFileCache) textsOf(cfg *config.Config) map[string][]scriptText {
	if sc.textsCfg != cfg {
		sc.textsCfg, sc.texts, sc.namedAt = cfg, map[string][]scriptText{}, time.Time{}
		for id, p := range cfg.Profiles {
			if p != nil && p.Kind == core.KindScript {
				sc.texts[id] = scriptTexts(p)
			}
		}
	}
	return sc.texts
}

// scriptPlanned is, by profile, the files the plans of its instances and
// its queued request name. status is the status document.
func (s *Server) scriptPlanned(ctx context.Context, status map[string]any) map[string][]string {
	planned := map[string][]string{}
	for _, i := range jlist(status["instances"]) {
		im := jmap(i)
		id := jstr(im["profile"])
		if jstr(im["scope"]) != "" {
			id = jstr(im["production"])
		}
		planned[id] = append(planned[id], jstrs(jmap(im["script"])["files"])...)
	}
	if queued, err := s.sched.QueuedFiles(ctx); err == nil {
		for id, fs := range queued {
			planned[id] = append(planned[id], fs...)
		}
	}
	return planned
}

// scriptNamed is the files of the models folder, in whatever folder of it,
// that a kind: script profile of cfg names by their path: a text that as a
// whole is one, or a file of planned. A path the path rule refuses (one that
// is absolute or has a ".." or a dot-folder) is never looked at. The texts
// are looked up again after scriptFilesEvery. Call it under the catalog's
// buildMu.
func (s *Server) scriptNamed(cfg *config.Config, planned map[string][]string) []string {
	u := modelFileUse{root: s.modelDir().Root, stat: os.Stat}
	sc := &s.catalog.scripts
	texts := sc.textsOf(cfg)
	if now := s.catalog.now(); sc.namedAt.IsZero() || sc.namedRoot != u.root || now.Sub(sc.namedAt) >= scriptFilesEvery {
		seen := map[string]bool{}
		sc.named, sc.namedRoot, sc.namedAt = nil, u.root, now
		for _, l := range texts {
			for _, t := range l {
				rel := strings.TrimPrefix(strings.TrimSpace(t.text), "./")
				if !seen[rel] && u.at(rel) != nil {
					sc.named = append(sc.named, rel)
				}
				seen[rel] = true
			}
		}
	}
	out := append([]string(nil), sc.named...)
	for id, files := range planned {
		if _, ok := texts[id]; !ok {
			continue
		}
		for _, f := range files {
			if rel := strings.TrimPrefix(f, "./"); u.at(rel) != nil {
				out = append(out, rel)
			}
		}
	}
	return out
}

// scriptFiles is, for each kind: script profile of cfg, the files among files
// it uses, the largest first: those it names (scriptNames and namedIn) and
// those of planned (scriptPlanned), so a file's row on the Models page lists
// the script profiles a delete of the file looks at. Call it under the
// catalog's buildMu.
func (s *Server) scriptFiles(cfg *config.Config, files []ModelFile, planned map[string][]string) map[string][]string {
	type statted struct {
		fi  os.FileInfo
		err error
	}
	stats := map[string]statted{} // one stat per path and build
	stat := func(p string) (os.FileInfo, error) {
		r, ok := stats[p]
		if !ok {
			r.fi, r.err = os.Stat(p)
			stats[p] = r
		}
		return r.fi, r.err
	}
	root := s.modelDir().Root
	uses := make([]modelFileUse, len(files))
	listing := root
	for i, f := range files {
		uses[i] = newModelFileUse(root, f.File, stat)
		listing += fmt.Sprintf("\x00%s\x00%v\x00%d\x00%d", f.File, f.Exists, f.SizeBytes, f.ModifiedMS)
	}

	sc := &s.catalog.scripts
	if now := s.catalog.now(); sc.cfg != cfg || sc.files != listing || now.Sub(sc.at) >= scriptFilesEvery {
		// profiles share most of their texts: each is matched once
		matched := map[string][]string{}
		filesOf := func(text string) []string {
			l, ok := matched[text]
			if !ok {
				for _, u := range uses {
					if u.namedIn(text) {
						l = append(l, u.file)
					}
				}
				matched[text] = l
			}
			return l
		}
		written := map[string]map[string]bool{}
		for id, texts := range sc.textsOf(cfg) {
			written[id] = map[string]bool{}
			for _, t := range texts {
				for _, f := range filesOf(t.text) {
					written[id][f] = true
				}
			}
		}
		sc.cfg, sc.files, sc.at, sc.written = cfg, listing, now, written
	}

	out := map[string][]string{}
	size := map[string]int64{}
	for _, f := range files {
		size[f.File] = f.SizeBytes
	}
	for id, w := range sc.written {
		var l []string
		for _, u := range uses {
			if w[u.file] || u.anyOf(planned[id]) {
				l = append(l, u.file)
			}
		}
		sort.Slice(l, func(i, j int) bool { return modelpath.MainFirst(l[i], size[l[i]], l[j], size[l[j]]) })
		if len(l) > 0 {
			out[id] = l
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
