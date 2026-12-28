package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// BuildDigest is the content digest of a whole build: the one 64-hex value
// Potluck shows and records for a build everywhere (GET /api/engines, the
// audit log, label bindings, allowlist entries). Its form is frozen; a
// change would make every recorded digest unmatchable.
//
// It is the lower-case hex sha256 of this text (UTF-8, every line ended by
// "\n", fields separated by one NUL byte, written here as \0):
//
//	runtime\0<runtime>                      always, first ("program" or "container")
//	image\0<image ref>                      only when the build has an image
//	platform\0<platform>\0<PlatformDigest>  one per platform
//	tools\0<platform>\0<PlatformDigest>     one per tools platform, the same definition over its files
//	lib\0<name>\0<sha256 of the file>       one per lib file; name relative to lib/ ("split.star")
//
// in that order of kinds, each kind's lines sorted by name in byte order.
// PlatformDigest (digest.go) is the lower-case hex sha256 of one line per
// file, sorted by path in byte order: path \0 lower-case sha256 \0 size in
// decimal \0 mode as engine.json writes it ("0644" when it leaves it out),
// each line ended by "\n". Engine and build names are not part of either,
// nor are tags or notes: the same bytes under two names have one digest.
// TestBuildDigestVector holds a worked example.
func BuildDigest(p Package) string { return DigestsOf(p).Build }

// Digests are a build's digests: the whole build's and each platform's
// and tools platform's (PlatformDigest).
type Digests struct {
	Build     string
	Platforms map[string]string
	Tools     map[string]string
}

// DigestsOf computes p's digests, hashing each platform's file list once.
func DigestsOf(p Package) Digests {
	d := Digests{Platforms: PlatformDigests(p), Tools: ToolsDigests(p)}
	var b strings.Builder
	fmt.Fprintf(&b, "runtime\x00%s\n", p.Runtime)
	if p.Image != "" {
		fmt.Fprintf(&b, "image\x00%s\n", p.Image)
	}
	writeDigests(&b, "platform", d.Platforms)
	writeDigests(&b, "tools", d.Tools)
	lib := make([]string, 0, len(p.Lib))
	for name := range p.Lib {
		lib = append(lib, name)
	}
	sort.Strings(lib)
	for _, name := range lib {
		sum := sha256.Sum256(p.Lib[name])
		fmt.Fprintf(&b, "lib\x00%s\x00%s\n", name, hex.EncodeToString(sum[:]))
	}
	sum := sha256.Sum256([]byte(b.String()))
	d.Build = hex.EncodeToString(sum[:])
	return d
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
