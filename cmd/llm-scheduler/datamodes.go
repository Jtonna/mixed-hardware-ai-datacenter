package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// The data folder holds the configuration, the audit log, the access key
// hashes (scheduler.db), the request log (usage.db), bench transcripts and
// the engine store. A role on the scheduler's machine runs as its own user
// (uid 64998), so nothing of this may be open to others: the scheduler
// creates its files that way (internal/privfile, the stores), and
// tightenDataDir brings a folder an older release left open to the same
// modes at every start.
//
// What a role may reach, and how:
//   - the data folder, the engine store and each engine's folder: 0711,
//     passed through, never listed;
//   - a build folder: the store's 0700 root, given to the roles' group
//     (root:<gid> 0750, read and search only) when a role of the build
//     first starts, and left so after it ends, until the build is replaced
//     (locallaunch.go): every role runs as the same uid, so a role can read
//     every build a role has run, never write one;
//   - its key file: the key folder local-launch/ is 0711 and the file is
//     its own, 0600 (locallaunch.go).
//
// Everything else: files 0600, folders 0700 (group and others nothing).
const keyFolderName = "local-launch" // locallaunch.go's KeyDir under the data folder

// dataChmod is os.Chmod; a test fails it.
var dataChmod = os.Chmod

// tightenDataDir makes data and engines (the engine store, which may lie
// elsewhere) private as above, with chmod (os.Chmod; tests fail it). It
// logs one INFO line when it changed anything, an ERROR for each path it
// could not change, and returns the first such problem ("path: error"),
// which turns local launches off (dataDirOff); the scheduler itself starts
// either way. A root (data, engines) that is a symbolic link is followed
// once (resolveRoot); links below it are not followed; build folders are
// left to the store.
func tightenDataDir(data, engines string, log *slog.Logger, chmod func(string, fs.FileMode) error) string {
	if runtime.GOOS == "windows" || data == "" {
		return ""
	}
	t := &tightener{log: log, chmod: chmod}
	data, engines = resolveRoot(data), resolveRoot(engines)
	store := func(root string) {
		t.set(root, pass)
		for _, e := range t.readDir(root) {
			p := filepath.Join(root, e.Name())
			switch {
			case strings.HasPrefix(e.Name(), "."): // .active.json, .labels, .verified, staging folders, temporary files
				t.tree(p)
			case e.IsDir(): // an engine's folder; its build folders are the store's
				t.set(p, pass)
			default:
				t.set(p, private)
			}
		}
	}
	t.set(data, pass)
	for _, e := range t.readDir(data) {
		p := filepath.Join(data, e.Name())
		switch {
		case p == engines:
			store(p)
		case e.Name() == keyFolderName && e.IsDir(): // 0711 with 0600 key files (locallaunch.go Prepare)
			t.set(p, pass)
			for _, k := range t.readDir(p) {
				t.set(filepath.Join(p, k.Name()), private)
			}
		default:
			t.tree(p)
		}
	}
	if !strings.HasPrefix(engines+string(filepath.Separator), filepath.Clean(data)+string(filepath.Separator)) {
		store(engines)
	}
	t.report("data folder made private: files 0600, folders closed to other users (a role on this machine runs as another user)")
	return t.problem
}

// The names of the files the scheduler writes in child_log_dir and
// history_dir, and nothing else: in a folder shared with other programs,
// only these are tightened. child_log_dir: the launcher's
// <UTC time>-<profile>-<id>.log (internal/instance childLogName), the
// pool's worker-/host-<name>-<launch>.log (internal/pool copyLogFinal),
// the launcher's writability probe .probe-*. history_dir:
// events-<UTC time>.jsonl (internal/history fileName).
var (
	childLogFiles = regexp.MustCompile(`^(\d{8}T\d{6}Z-.+\.log|(worker|host)-.+\.log|\.probe-.+)$`)
	historyFiles  = regexp.MustCompile(`^events-\d{8}T\d{6}Z\.jsonl$`)
)

// tightenLogDir makes dir (child_log_dir or history_dir; "" or missing:
// nothing) private at start, as tightenDataDir does the data folder: the
// files the scheduler writes there (ours) 0600, and the folder 0700 when
// it holds nothing else. A folder that also holds other files (an operator
// pointed it at a shared folder) keeps its mode, with a WARN: only ours
// are changed. Returns the first problem, as tightenDataDir.
func tightenLogDir(dir string, ours *regexp.Regexp, log *slog.Logger, chmod func(string, fs.FileMode) error) string {
	if runtime.GOOS == "windows" || dir == "" {
		return ""
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	dir = resolveRoot(dir)
	t := &tightener{log: log, chmod: chmod}
	foreign := 0
	for _, e := range t.readDir(dir) {
		if !e.Type().IsRegular() || !ours.MatchString(e.Name()) {
			foreign++
			continue
		}
		t.set(filepath.Join(dir, e.Name()), private)
	}
	if foreign == 0 {
		t.set(dir, private)
	} else {
		log.Warn("a log folder holds files the scheduler did not write: its own files were made private, the folder's mode is left", "dir", dir, "other_entries", foreign)
	}
	t.report("log folder made private: files 0600, the folder 0700 (a role on this machine runs as another user)")
	return t.problem
}

// resolveRoot is root with its symbolic links resolved: a configured
// folder that is a link is tightened where it points. A root that cannot
// be resolved is returned cleaned (what reads it reports the problem).
func resolveRoot(root string) string {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		return r
	}
	return filepath.Clean(root)
}

func pass(m fs.FileMode) fs.FileMode    { return m &^ 0o066 } // others and the group may only pass through
func private(m fs.FileMode) fs.FileMode { return m &^ 0o077 }

// tightener changes modes, records what it changed and the first problem;
// every path it cannot read or change is an ERROR naming it.
type tightener struct {
	log     *slog.Logger
	chmod   func(string, fs.FileMode) error
	list    func(string) ([]fs.DirEntry, error) // os.ReadDir when nil (a test fails it)
	changed []string
	problem string
}

func (t *tightener) fail(p string, err error, attrs ...any) {
	t.log.Error("a data file could not be made private; local launches are off", append([]any{"path", p, "err", err}, attrs...)...)
	if t.problem == "" {
		t.problem = p + ": " + err.Error()
	}
}

// set gives p want(its mode); a symbolic link is left alone, a path gone
// meanwhile is no problem.
func (t *tightener) set(p string, want func(fs.FileMode) fs.FileMode) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.fail(p, err)
		return
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return
	}
	m := fi.Mode().Perm()
	w := want(m)
	if w == m {
		return
	}
	if err := t.chmod(p, w); err != nil {
		t.fail(p, err, "mode", fmt.Sprintf("%04o", m), "want", fmt.Sprintf("%04o", w))
		return
	}
	t.changed = append(t.changed, fmt.Sprintf("%s %04o->%04o", p, m, w))
}

// readDir lists p; a folder that cannot be listed is a problem (its
// contents are left unchecked).
func (t *tightener) readDir(p string) []fs.DirEntry {
	list := t.list
	if list == nil {
		list = os.ReadDir
	}
	ents, err := list(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.fail(p, err)
	}
	return ents
}

// tree makes everything under root private.
func (t *tightener) tree(root string) {
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				t.fail(p, err)
			}
			return nil
		}
		t.set(p, private)
		return nil
	})
}

// report logs what changed, once.
func (t *tightener) report(msg string) {
	if len(t.changed) == 0 {
		return
	}
	shown := t.changed
	if len(shown) > 20 {
		shown = shown[:20]
	}
	t.log.Info(msg, "changed", len(t.changed), "paths", strings.Join(shown, "; "))
}

// dataDirOffWords is the local-launch off reason for a data folder problem
// (why from tightenDataDir; "" for none).
func dataDirOffWords(why string) string {
	if why == "" {
		return ""
	}
	return "the data folder could not be made private (" + why + "); a role there could read the scheduler's files"
}

// localStopper is what the exit paths need of the local launcher
// (*scheduler.LocalLaunch; a test counts the calls).
type localStopper interface{ Shutdown() error }

// localStopperOf is l as a localStopper, nil for none.
func localStopperOf(l *scheduler.LocalLaunch) localStopper {
	if l == nil {
		return nil
	}
	return l
}

// stopLocalRoles ends local launches at exit (LocalLaunch.Shutdown): every
// process of the roles' user is killed, also one that left its role's
// process group. nil (no local launches): nothing.
func stopLocalRoles(l localStopper, log *slog.Logger) {
	if l == nil {
		return
	}
	if err := l.Shutdown(); err != nil {
		log.Error("local roles: processes of the roles' user are left at exit", "err", err)
		return
	}
	log.Debug("local roles stopped: no process of the roles' user is left")
}
