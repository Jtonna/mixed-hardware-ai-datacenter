package api

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/engine"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/script"
)

// engineUse is one reason a build or an engine is in use: the prose a
// person reads (Message: the strings of uses and reasons in a 409) and what
// a tool reads (Kind, from the fixed set below, and the thing it names). A
// 409 of DELETE /api/engines/{engine}/{build} lists them as uses_detail, in
// the order of reasons (docs/engine-packages.md, "Why a removal is refused").
type engineUse struct {
	Kind    string `json:"kind"`
	Profile string `json:"profile,omitempty"`
	Stage   string `json:"stage,omitempty"`
	Node    string `json:"node,omitempty"`
	Line    int    `json:"line,omitempty"`
	// Library is the library file that names the engine, as
	// "@<engine>//<file> (build <build>)".
	Library string `json:"library,omitempty"`
	// Entry is the allowlist entry that names the build (local_allowlist).
	Entry   string `json:"entry,omitempty"`
	Message string `json:"message"`
}

// The kinds of engineUse. A new kind is an API change: add it to the docs.
const (
	useActive           = "active"            // the engine's active build, with another build to make active
	useInstance         = "instance"          // an instance of a profile runs on the build
	useQueuedPlan       = "queued_plan"       // a queued plan of a profile names the build
	useScriptRunning    = "script_running"    // a profile's script is planning: it may name any build
	usePin              = "pin"               // a profile's engines field pins this build
	useSchedulerUnknown = "scheduler_unknown" // the scheduler did not answer
	useNode             = "node"              // a node holds the build's engine set, or may
	useRegisteredEngine = "registered_engine" // the engine is built in (engine.Lookup)
	useProfilePin       = "profile_pin"       // a profile's engines field pins another build of the engine
	useScriptMention    = "script_mention"    // a profile's script names the engine; or its options or script name the build, when others are listed (scriptnames.go)
	useScriptIndirect   = "script_indirect"   // a profile's script calls engine() with a name that is not a literal, or uses the built-in as a value (E = engine)
	useScriptUnreadable = "script_unreadable" // a profile's script does not parse
	useLibraryMention   = "library_mention"   // a library file the profile loads names the engine
	useLibraryIndirect  = "library_indirect"  // a library file the profile loads calls engine() with a name that is not a literal, uses the built-in as a value, or does not parse
	useConfigChanged    = "config_changed"    // the configuration changed while the last build was being removed
	useLocalAllowlist   = "local_allowlist"   // the scheduler machine's allowlist (LLM_SCHEDULER_LOCAL_ENGINES) names the build with its digest
)

func useMessages(us []engineUse) []string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = u.Message
	}
	return out
}

// Removing an engine's last build (DELETE /api/engines/{engine}/{build} when
// no other build of the engine is listed) takes the engine out of the store,
// so on top of the build's own uses (engineUses) it is refused while
// anything may still use the engine at all. It fails closed: a profile that
// cannot be shown not to name the engine counts.
//
//   - an engine the registry knows (engine.Lookup, the check that decides
//     which engines a non-script profile may name, config/validate.go): a
//     profile can name it without a script, and the built-in kinds move
//     onto its package; before this route allowed the active build to go,
//     the active build rule kept it, and this rule keeps it the same;
//   - any profile, of any kind and stage (test profiles too), whose engines
//     field pins the engine to another build (a pin of this build is a use
//     of the build, which the scheduler names);
//   - any kind: script profile whose script names the engine:
//     load("@<engine>//...") or engine("<engine>", ...), read from the
//     syntax tree (script.EngineMentions: comments and data strings are not
//     mentions), or calls engine() with a name that is not a literal
//     (engine(ROLE)): which engine that is is known only at run time;
//   - the same for the library files the profile loads: every file of
//     every listed build of each engine it loads from (its pin or the
//     active build decides which build runs; any may), and on through the
//     loads in those files.
//
// The built-in used any other way than called by its name (E = engine,
// mk(engine), a default, a lambda, a binding of the name) counts as an
// indirect name too (script.EngineMentions): Starlark has no other way to
// reach it, so nothing is unseen.
//
// Each reason names the profile and its stage and says what to change.
// lastBuildUses is that list for the configuration at hand; pkgs is the
// store's list (ref's own engine's files are not read: a load of them is
// already a mention).
func lastBuildUses(cfgProfiles map[string]*core.Profile, ref enginestore.Ref, pkgs []enginestore.Package) []engineUse {
	var out []engineUse
	if _, ok := engine.Lookup(ref.Engine); ok {
		out = append(out, engineUse{Kind: useRegisteredEngine,
			Message: fmt.Sprintf("engine %s is a registered engine (profiles may name it without a script): its last build is not removed through the API", ref.Engine)})
	}
	names := make([]string, 0, len(cfgProfiles))
	for name := range cfgProfiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := cfgProfiles[name]
		if p == nil {
			continue
		}
		stage, _ := config.EffectiveStage(p)
		who := fmt.Sprintf("profile %s (stage %s)", name, stage)
		use := func(kind string, line int, lib, msg string) {
			out = append(out, engineUse{Kind: kind, Profile: name, Stage: string(stage), Line: line, Library: lib, Message: who + ": " + msg})
		}
		if b, ok := p.Engines[ref.Engine]; ok {
			if b != ref.Build {
				use(useProfilePin, 0, "", fmt.Sprintf("its engines field pins engine %s to build %s; remove %s from its engines field, or delete the profile", ref.Engine, b, ref.Engine))
			}
			continue
		}
		if p.Kind != core.KindScript {
			continue
		}
		ms, err := script.EngineMentions(p.Script)
		if err != nil {
			use(useScriptUnreadable, 0, "", fmt.Sprintf("its script cannot be read (%v), so it may name engine %s; fix or delete the profile", err, ref.Engine))
			continue
		}
		named, indirect := splitMentions(ms, ref.Engine)
		if len(named.at) > 0 {
			use(useScriptMention, named.first, "", fmt.Sprintf("its script names engine %s at %s; change or remove those lines, or delete the profile", ref.Engine, strings.Join(named.at, ", ")))
		}
		if len(indirect.at) > 0 {
			use(useScriptIndirect, indirect.first, "", fmt.Sprintf(`its script names its engine indirectly at %s, so it cannot be proved not to use engine %s; write the engine's name there as a literal (engine("<name>")), or delete the profile, then remove the build again`,
				strings.Join(indirect.at, ", "), ref.Engine))
		}
		for _, l := range libraryUses(ms, ref, pkgs) {
			use(l.kind, l.line, l.lib, l.msg)
		}
	}
	return out
}

// lines is where a script names something: "line N: <call>" each, and the
// first line.
type lines struct {
	at    []string
	first int
}

func (l *lines) add(m script.EngineMention) {
	if l.first == 0 {
		l.first = m.Line
	}
	l.at = append(l.at, fmt.Sprintf("line %d: %s", m.Line, m.Call))
}

// splitMentions is where ms names engine e, and where it names an engine
// indirectly.
func splitMentions(ms []script.EngineMention, e string) (named, indirect lines) {
	for _, m := range ms {
		switch {
		case m.Computed:
			indirect.add(m)
		case m.Engine == e:
			named.add(m)
		}
	}
	return named, indirect
}

type libUse struct {
	kind, lib, msg string
	line           int
}

// libraryUses reads the library files a script's loads reach: for each
// engine it loads from (other than ref's), every file of every listed build
// of that engine, and on through those files' own loads. A file that names
// ref's engine, calls engine() with a name that is not a literal, or does
// not parse is a use: one reason per file and build.
func libraryUses(ms []script.EngineMention, ref enginestore.Ref, pkgs []enginestore.Package) []libUse {
	byEngine := map[string][]enginestore.Package{}
	for _, p := range pkgs {
		byEngine[p.Engine] = append(byEngine[p.Engine], p)
	}
	var out []libUse
	seen := map[string]bool{}
	queue := loadedEngines(ms)
	for len(queue) > 0 {
		e := queue[0]
		queue = queue[1:]
		if e == ref.Engine || seen[e] {
			continue
		}
		seen[e] = true
		for _, p := range byEngine[e] {
			files := make([]string, 0, len(p.Lib))
			for f := range p.Lib {
				files = append(files, f)
			}
			sort.Strings(files)
			for _, f := range files {
				lib := fmt.Sprintf("@%s//%s (build %s)", e, strings.TrimPrefix(f, "lib/"), p.Build)
				lms, err := script.EngineMentions(string(p.Lib[f]))
				if err != nil {
					out = append(out, libUse{kind: useLibraryIndirect, lib: lib,
						msg: fmt.Sprintf("it loads from engine %s, whose library file %s cannot be read (%v), so it may name engine %s; stop loading from %s, remove that build of %s, or delete the profile", e, lib, err, ref.Engine, e, e)})
					continue
				}
				queue = append(queue, loadedEngines(lms)...)
				named, indirect := splitMentions(lms, ref.Engine)
				if len(named.at) > 0 {
					out = append(out, libUse{kind: useLibraryMention, lib: lib, line: named.first,
						msg: fmt.Sprintf("it loads from engine %s, whose library file %s names engine %s at %s; stop loading from %s, remove that build of %s, or delete the profile", e, lib, ref.Engine, strings.Join(named.at, ", "), e, e)})
				}
				if len(indirect.at) > 0 {
					out = append(out, libUse{kind: useLibraryIndirect, lib: lib, line: indirect.first,
						msg: fmt.Sprintf("it loads from engine %s, whose library file %s names its engine indirectly at %s, so it cannot be proved not to use engine %s; stop loading from %s, remove that build of %s, or delete the profile", e, lib, strings.Join(indirect.at, ", "), ref.Engine, e, e)})
				}
			}
		}
	}
	return out
}

// loadedEngines is the engines ms loads library files from, in order.
func loadedEngines(ms []script.EngineMention) []string {
	var out []string
	for _, m := range ms {
		if !m.Computed && strings.HasPrefix(m.Call, "load(") {
			out = append(out, m.Engine)
		}
	}
	return out
}
