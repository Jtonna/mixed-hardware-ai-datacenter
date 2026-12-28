package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// BuildDigest is the sha256 of everything a package holds, one line per
// part in a fixed order: its runtime, its image (runtime container), the
// PlatformDigest of each platform, the same digest of each tools platform,
// and each lib file's sha256, every list sorted by name. Two packages with
// the same BuildDigest hold the same bytes, whatever they are named; a
// build removed and imported again under the same name with other bytes
// gets another digest. Tags and notes (labels.go) are not part of it.
func BuildDigest(p Package) string {
	var b strings.Builder
	fmt.Fprintf(&b, "runtime\x00%s\n", p.Runtime)
	if p.Image != "" {
		fmt.Fprintf(&b, "image\x00%s\n", p.Image)
	}
	writeDigests(&b, "platform", PlatformDigests(p))
	writeDigests(&b, "tools", ToolsDigests(p))
	lib := make([]string, 0, len(p.Lib))
	for name := range p.Lib {
		lib = append(lib, name)
	}
	sort.Strings(lib)
	for _, name := range lib {
		fmt.Fprintf(&b, "lib\x00%s\x00%s\n", name, shaHex(p.Lib[name]))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// PlatformDigests is PlatformDigest for every platform of p.
func PlatformDigests(p Package) map[string]string {
	out := make(map[string]string, len(p.Platforms))
	for name := range p.Platforms {
		out[name], _ = PlatformDigest(p, name)
	}
	return out
}

// ToolsDigests is the PlatformDigest definition applied to each tools
// platform of p (the programs the scheduler may run, not sent to nodes).
func ToolsDigests(p Package) map[string]string {
	return PlatformDigests(Package{Platforms: p.Tools})
}

func writeDigests(b *strings.Builder, kind string, m map[string]string) {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(b, "%s\x00%s\x00%s\n", kind, name, m[name])
	}
}
