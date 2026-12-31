package enginesets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Dedupe (Config.Dedupe): a set file whose bytes the agent already holds is
// a hard link to them, not a second copy. On a RAM-only node the llama
// engine set is built from the same bytes as the release programs, so
// without this the node would hold rpc-server and llama-server twice in RAM.
//
// Rules:
//   - a source is a file the agent already verified by sha256: a release
//     program (Config.Shared, checked against the registration's sums) or a
//     file of a held set (checked against its manifest). A name alone is
//     never trusted;
//   - a source is used only when it is a regular file with the size and the
//     mode the manifest gives the set's file (a link shares the inode's mode,
//     and nothing chmods a linked file);
//   - after linking, the link is hashed and checked exactly as a fetched file
//     is; the link is the held file's own inode, so this re-hashes the held
//     bytes at link time. A link that does not verify is removed and the
//     file fetched;
//   - a link that fails (another filesystem: EXDEV, a source just removed)
//     falls back to the fetch, with one debug line;
//   - nothing writes into a held file: set files are created with O_EXCL in
//     a fresh <build>.part/ and the folder renamed, release programs are
//     written as <name>.part and renamed over the old name (a new inode), so
//     a link keeps the bytes it was made with. Mode bits are not lowered to
//     make links read-only: the inode's mode is the release program's too,
//     and the manifest names the mode the set's file must have;
//   - eviction removes names only (os.RemoveAll), never the bytes another
//     name still holds.

// linkHeld links into part every file of the set whose bytes the agent
// already holds. It returns the linked paths and the files still to fetch.
func (s *Store) linkHeld(part string, files []agentproto.EngineFile) (linked []string, toFetch []agentproto.EngineFile) {
	if !s.cfg.Dedupe {
		return nil, files
	}
	sources := s.heldSources()
	for _, f := range files {
		dst := filepath.Join(part, filesDir, filepath.FromSlash(f.Path))
		if s.linkOne(sources[strings.ToLower(f.SHA256)], dst, f) {
			linked = append(linked, dst)
			continue
		}
		toFetch = append(toFetch, f)
	}
	return linked, toFetch
}

// heldSources maps a lower-case sha256 to the verified files that have it:
// the release programs first, then the files of the held sets.
func (s *Store) heldSources() map[string][]string {
	out := map[string][]string{}
	if s.cfg.Shared != nil {
		shared := s.cfg.Shared()
		paths := make([]string, 0, len(shared))
		for p := range shared {
			paths = append(paths, p)
		}
		slices.Sort(paths)
		for _, p := range paths {
			sum := strings.ToLower(shared[p])
			out[sum] = append(out[sum], p)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.sets {
		if h.unchecked {
			continue // not verified: no source
		}
		for _, f := range h.files {
			sum := strings.ToLower(f.SHA256)
			out[sum] = append(out[sum], filepath.Join(h.set.Dir, filepath.FromSlash(f.Path)))
		}
	}
	return out
}

// linkOne makes dst a hard link to the first source that matches f and
// verifies after linking. It reports false when the file must be fetched,
// with one debug line when a source was tried.
func (s *Store) linkOne(sources []string, dst string, f agentproto.EngineFile) bool {
	if len(sources) == 0 {
		return false
	}
	mode, err := fileMode(f)
	if err != nil {
		return false // the fetch reports the bad mode
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false
	}
	tried := 0
	var why error
	for _, src := range sources {
		if fi, err := os.Lstat(src); err != nil || !usable(fi, mode, f.Size) {
			continue
		}
		tried++
		if err := s.link(src, dst); err != nil {
			why = err
			continue
		}
		if linkVerifies(dst, mode, f) {
			return true
		}
		why = errors.New("the linked file does not verify")
		if err := s.unlink(dst); err != nil && !os.IsNotExist(err) {
			// Stop here: the fetch will not write over it (O_EXCL).
			why = fmt.Errorf("%v, and removing it failed: %w", why, err)
			break
		}
	}
	if tried > 0 {
		s.log.Debug("engine set file not linked, fetched instead", "file", f.Path, "tried", tried, "err", why)
	}
	return false
}

// usable reports whether a file can stand for a set file of this mode and
// size: a regular file (not a link to one) with exactly that mode.
func usable(fi os.FileInfo, mode os.FileMode, size int64) bool {
	return fi.Mode().IsRegular() && fi.Mode().Perm() == mode && (size <= 0 || fi.Size() == size)
}

// linkVerifies checks what the link step made exactly as a fetched file is
// checked, and also that it is a regular file with the manifest's mode. The
// link is the held file's own inode, so this re-hashes the held bytes.
func linkVerifies(dst string, mode os.FileMode, f agentproto.EngineFile) bool {
	fi, err := os.Lstat(dst)
	if err != nil || !usable(fi, mode, f.Size) {
		return false
	}
	sum, n, err := hashFile(dst)
	return err == nil && strings.EqualFold(sum, f.SHA256) && (f.Size <= 0 || n == f.Size)
}

// heldBytesLocked is what the store takes from the budget: the held sets
// plus the files already linked into a set being fetched. Without Dedupe it
// is the sum of the sets' manifest bytes. With Dedupe each file (inode)
// counts once however many sets name it, and not at all while a name
// outside the store also holds it (a release program): removing the sets
// would not free those bytes. Called with s.mu held.
func (s *Store) heldBytesLocked(linked []string) int64 {
	if !s.cfg.Dedupe {
		var total int64
		for _, h := range s.sets {
			total += h.set.Bytes
		}
		return total
	}
	return storeBytes(s.pathsLocked(linked, nil))
}

// pathsLocked lists linked and the files of every held set but skip.
func (s *Store) pathsLocked(linked []string, skip *held) []string {
	paths := slices.Clone(linked)
	for _, h := range s.sets {
		if h == skip {
			continue
		}
		for _, f := range h.files {
			paths = append(paths, filepath.Join(h.set.Dir, filepath.FromSlash(f.Path)))
		}
	}
	return paths
}

// victimLocked returns the set to evict next so that bytes fit the budget
// beside linked, or nil when no eviction can make room; inUse is what the
// sets in use (and linked) take. Without Dedupe: the least recently used
// set not in use, as before. With Dedupe: nil at once when the sets in use
// alone leave no room; else the least recently used idle set whose removal
// frees bytes, and only when none does the least recently used idle set
// (sets that share a file free it only together). Called with s.mu held.
func (s *Store) victimLocked(linked []string, bytes, budget, total int64) (victim *held, inUse int64) {
	lru := func(ok func(*held) bool) *held {
		var v *held
		for _, h := range s.sets {
			if h.inUse == 0 && ok(h) && (v == nil || h.used.Before(v.used)) {
				v = h
			}
		}
		return v
	}
	all := func(*held) bool { return true }
	if !s.cfg.Dedupe {
		return lru(all), total
	}
	inUsePaths := slices.Clone(linked)
	for _, h := range s.sets {
		if h.inUse > 0 {
			for _, f := range h.files {
				inUsePaths = append(inUsePaths, filepath.Join(h.set.Dir, filepath.FromSlash(f.Path)))
			}
		}
	}
	inUse = storeBytes(inUsePaths)
	if inUse+bytes > budget {
		return nil, inUse
	}
	if v := lru(func(h *held) bool { return storeBytes(s.pathsLocked(linked, h)) < total }); v != nil {
		return v, inUse
	}
	return lru(all), inUse
}

// storeBytes is the bytes that removing every one of paths would free: a
// file whose names are all in paths counts once, one with a name elsewhere
// not at all. Where file identity is unknown every path counts.
func storeBytes(paths []string) int64 {
	type inode struct {
		size         int64
		nlink, names uint64
	}
	byID := map[fileID]*inode{}
	var total int64
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		id, nlink, ok := identify(fi)
		if !ok {
			total += fi.Size()
			continue
		}
		in := byID[id]
		if in == nil {
			in = &inode{size: fi.Size(), nlink: nlink}
			byID[id] = in
		}
		in.names++
	}
	for _, in := range byID {
		if in.names >= in.nlink {
			total += in.size
		}
	}
	return total
}
