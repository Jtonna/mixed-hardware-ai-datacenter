package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// PlatformDigestVersion is the first record of PlatformDigest's input.
const PlatformDigestVersion = "potluck-engine-platform-digest/1"

// PlatformDigest is the sha256 (64 lower-case hex digits) of one
// platform's files, for people to see which platforms a merge left alone.
// It is not the build's digest: the one value that names a build's bytes
// is BuildDigest (digest.go). Its input uses BuildDigest's record form,
//
//	["potluck-engine-platform-digest/1"]
//	["platform", <key>, <path>, <sha256>, <size>, <mode>]   the platform's files, sorted by path
//
// each record the JSON array encoding (encoding/json, no spaces) of a list
// of strings followed by "\n", with sha256, size and mode written as in
// BuildDigest. ok is false when p has no such platform.
func PlatformDigest(p Package, platform string) (string, bool) {
	files, ok := p.Platforms[platform]
	if !ok {
		return "", false
	}
	return filesDigest("platform", platform, files), true
}

// PlatformDigests is PlatformDigest for every platform of p.
func PlatformDigests(p Package) map[string]string { return digestsOf("platform", p.Platforms) }

// ToolsDigests is the same digest for every tools platform of p, with
// "tools" in the place of "platform" in its records.
func ToolsDigests(p Package) map[string]string { return digestsOf("tools", p.Tools) }

func digestsOf(kind string, set map[string][]File) map[string]string {
	out := make(map[string]string, len(set))
	for key, files := range set {
		out[key] = filesDigest(kind, key, files)
	}
	return out
}

func filesDigest(kind, key string, files []File) string {
	h := sha256.New()
	rec := func(fields ...string) {
		b, _ := json.Marshal(fields) // a []string always encodes
		h.Write(b)
		h.Write([]byte{'\n'})
	}
	rec(PlatformDigestVersion)
	fs := append([]File(nil), files...)
	sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
	for _, f := range fs {
		rec(kind, key, f.Path, strings.ToLower(f.SHA256), fmt.Sprint(f.Size), fmt.Sprintf("%04o", uint32(f.Perm())))
	}
	return hex.EncodeToString(h.Sum(nil))
}
