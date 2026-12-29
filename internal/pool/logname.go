package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// logIDMax is the most bytes of a node's name kept in a log file name.
const logIDMax = 64

// logFileID is the id a worker or host launch log file of a node is named
// by: its registered name when that is already clean (only a-z, 0-9, '.',
// '_' and '-', no "..", at most logIDMax bytes); otherwise the name
// cleaned (others become '_', ".." is broken up, cut at logIDMax), or the
// node's id cleaned when nothing of the name is left, or "node", followed
// by a short hash of the name, so two names that clean alike stay
// distinct.
func logFileID(name, node string) string {
	s := logSlug(name)
	if s == name && hasAlnum(s) {
		return s
	}
	if !hasAlnum(s) {
		if s = logSlug(node); !hasAlnum(s) {
			s = "node"
		}
	}
	h := sha256.Sum256([]byte(name))
	return s + "-" + hex.EncodeToString(h[:4])
}

func logSlug(s string) string {
	b := []byte(s)
	if len(b) > logIDMax {
		b = b[:logIDMax]
	}
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		case c >= 'A' && c <= 'Z':
			b[i] = c + 'a' - 'A'
		default:
			b[i] = '_'
		}
	}
	out := string(b)
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "_.")
	}
	return out
}

func hasAlnum(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r >= 'a' && r <= 'z' || r >= '0' && r <= '9' }) >= 0
}

// logFilePath is file in dir, only when the resolved path is a file
// directly inside dir: its last element is file itself.
func logFilePath(dir, file string) (string, bool) {
	if strings.ContainsRune(file, 0) {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil || filepath.Base(filepath.Join(abs, file)) != file {
		return "", false
	}
	return filepath.Join(dir, file), true
}
