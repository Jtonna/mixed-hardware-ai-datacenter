package snapshot

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// mappingRefusal says why a private mapping may not be written at path,
// nil when it may: path is a symlink, or it lands inside a git repository
// once every symlink of its folders is resolved. A repository is a folder
// with .git (a directory, or the file of a worktree) or a bare one (HEAD
// and objects); git itself is asked too when it is installed.
func mappingRefusal(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(abs); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refused: the private mapping %s is a symlink; give the real path (--mapping)", path)
	}
	dir, err := resolvedDir(filepath.Dir(abs))
	if err != nil {
		return err
	}
	if repo, in := insideRepo(dir); in {
		return fmt.Errorf("refused: the private mapping %s would be inside the git repository %s; write it elsewhere (--mapping)", path, repo)
	}
	return nil
}

// resolvedDir is dir with the symlinks of its deepest existing ancestor
// resolved and the missing rest joined back on.
func resolvedDir(dir string) (string, error) {
	rest := ""
	for {
		if _, err := os.Lstat(dir); err == nil {
			real, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return "", err
			}
			return filepath.Join(real, rest), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		up := filepath.Dir(dir)
		if up == dir {
			return filepath.Join(dir, rest), nil
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = up
	}
}

// insideRepo: dir or a folder above it is a git repository.
func insideRepo(dir string) (string, bool) {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, true
		}
		if isBareRepo(d) {
			return d, true
		}
		up := filepath.Dir(d)
		if up == d {
			break
		}
		d = up
	}
	return gitSays(dir)
}

func isBareRepo(d string) bool {
	h, err1 := os.Stat(filepath.Join(d, "HEAD"))
	o, err2 := os.Stat(filepath.Join(d, "objects"))
	return err1 == nil && err2 == nil && h.Mode().IsRegular() && o.IsDir()
}

// gitSays asks git (when installed) whether the deepest existing folder of
// dir is in a work tree or a git directory; an error says no (the walk
// above is the rule, git a second opinion).
func gitSays(dir string) (string, bool) {
	git, err := exec.LookPath("git")
	if err != nil {
		return "", false
	}
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", false
		}
		dir = up
	}
	cmd := exec.Command(git, "-C", dir, "rev-parse", "--is-inside-work-tree", "--is-inside-git-dir")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	if strings.Contains(string(out), "true") {
		return dir, true
	}
	return "", false
}

// WriteFiles writes the snapshot, checked clean, and its mapping. The
// mapping is refused inside a git checkout; nothing is written when either
// would be refused.
func WriteFiles(s *Snapshot, m *Mapping, snapPath, mapPath string) error {
	if err := mappingRefusal(mapPath); err != nil {
		return err
	}
	b, err := s.Encode()
	if err != nil {
		return err
	}
	found, err := Check(b, m.Real())
	if err != nil {
		return err
	}
	if len(found) > 0 {
		return fmt.Errorf("refused: the anonymized snapshot still names a machine (%d findings), first: %s", len(found), found[0])
	}
	m.Snapshot = filepath.Base(snapPath)
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := writePrivate(mapPath, append(mb, '\n')); err != nil {
		return err
	}
	return os.WriteFile(snapPath, b, 0o644)
}

// writePrivate writes b to path as a 0600 file, also over an existing file
// of a wider mode (os.WriteFile keeps an existing file's mode): a new file
// is created exclusively beside it and renamed over it.
func writePrivate(path string, b []byte) error {
	tmp := path + ".new"
	_ = os.Remove(tmp) // a leftover of an interrupted write
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// ReadMapping reads a private mapping file.
func ReadMapping(path string) (*Mapping, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Mapping
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("mapping: %w", err)
	}
	if m.Format != MappingFormat {
		return nil, fmt.Errorf("mapping: format %q, this reads %s", m.Format, MappingFormat)
	}
	return &m, nil
}
