package main

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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
// either way. Symbolic links are not followed; build folders are left to
// the store.
func tightenDataDir(data, engines string, log *slog.Logger, chmod func(string, fs.FileMode) error) string {
	if runtime.GOOS == "windows" || data == "" {
		return ""
	}
	var changed []string
	problem := ""
	set := func(p string, want func(fs.FileMode) fs.FileMode) {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
			return
		}
		m := fi.Mode().Perm()
		w := want(m)
		if w == m {
			return
		}
		if err := chmod(p, w); err != nil {
			log.Error("a data file could not be made private; local launches are off", "path", p, "mode", fmt.Sprintf("%04o", m), "want", fmt.Sprintf("%04o", w), "err", err)
			if problem == "" {
				problem = p + ": " + err.Error()
			}
			return
		}
		changed = append(changed, fmt.Sprintf("%s %04o->%04o", p, m, w))
	}
	pass := func(m fs.FileMode) fs.FileMode { return m &^ 0o066 } // others and the group may only pass through
	private := func(m fs.FileMode) fs.FileMode { return m &^ 0o077 }
	privateTree := func(root string) {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil {
				set(p, private)
			}
			return nil
		})
	}
	engines = filepath.Clean(engines)
	store := func(root string) {
		set(root, pass)
		ents, _ := os.ReadDir(root)
		for _, e := range ents {
			p := filepath.Join(root, e.Name())
			switch {
			case strings.HasPrefix(e.Name(), "."): // .active.json, .labels, .verified, staging folders, temporary files
				privateTree(p)
			case e.IsDir(): // an engine's folder; its build folders are the store's
				set(p, pass)
			default:
				set(p, private)
			}
		}
	}
	set(data, pass)
	ents, _ := os.ReadDir(data)
	for _, e := range ents {
		p := filepath.Join(data, e.Name())
		switch {
		case p == engines:
			store(p)
		case e.Name() == keyFolderName && e.IsDir(): // 0711 with 0600 key files (locallaunch.go Prepare)
			set(p, pass)
			kids, _ := os.ReadDir(p)
			for _, k := range kids {
				set(filepath.Join(p, k.Name()), private)
			}
		default:
			privateTree(p)
		}
	}
	if !strings.HasPrefix(engines+string(filepath.Separator), filepath.Clean(data)+string(filepath.Separator)) {
		store(engines)
	}
	if len(changed) > 0 {
		shown := changed
		if len(shown) > 20 {
			shown = shown[:20]
		}
		log.Info("data folder made private: files 0600, folders closed to other users (a role on this machine runs as another user)",
			"changed", len(changed), "paths", strings.Join(shown, "; "))
	}
	return problem
}

// dataDirOffWords is the local-launch off reason for a data folder problem
// (why from tightenDataDir; "" for none).
func dataDirOffWords(why string) string {
	if why == "" {
		return ""
	}
	return "the data folder could not be made private (" + why + "); a role there could read the scheduler's files"
}

// stopLocalRoles ends local launches at exit (LocalLaunch.Shutdown): every
// process of the roles' user is killed, also one that left its role's
// process group. nil (no local launches): nothing.
func stopLocalRoles(l *scheduler.LocalLaunch, log *slog.Logger) {
	if l == nil {
		return
	}
	if err := l.Shutdown(); err != nil {
		log.Error("local roles: processes of the roles' user are left at exit", "err", err)
		return
	}
	log.Debug("local roles stopped: no process of the roles' user is left")
}
