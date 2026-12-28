package snapshot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// InsideGitCheckout reports whether path would land inside a git checkout
// (a directory with .git above it): a private mapping must never go there.
func InsideGitCheckout(path string) (string, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	for dir := filepath.Dir(abs); ; {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", false
		}
		dir = up
	}
}

// WriteFiles writes the snapshot, checked clean, and its mapping. The
// mapping is refused inside a git checkout; nothing is written when either
// would be refused.
func WriteFiles(s *Snapshot, m *Mapping, snapPath, mapPath string) error {
	if repo, in := InsideGitCheckout(mapPath); in {
		return fmt.Errorf("refused: the private mapping %s would be inside the git checkout %s; write it elsewhere (--mapping)", mapPath, repo)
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
	if err := os.WriteFile(mapPath, append(mb, '\n'), 0o600); err != nil {
		return err
	}
	return os.WriteFile(snapPath, b, 0o644)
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
