package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// PlatformDigest is the sha256 of what a package holds for one platform:
// every file's path, sha256, size and mode, sorted by path. Two packages
// with the same digest for a platform run the same bytes there. A build
// name does not pin bytes: a build that is not active and not in use can
// be removed and imported again with other content under the same name
// (both are API writes), so whatever must run only known bytes pins this
// digest, not the name. ok is false when the package has no files for
// platform.
func PlatformDigest(p Package, platform string) (string, bool) {
	files, ok := p.Platforms[platform]
	if !ok {
		return "", false
	}
	fs := append([]File(nil), files...)
	sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
	var b strings.Builder
	for _, f := range fs {
		fmt.Fprintf(&b, "%s\x00%s\x00%d\x00%s\n", f.Path, strings.ToLower(f.SHA256), f.Size, f.Mode)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), true
}
