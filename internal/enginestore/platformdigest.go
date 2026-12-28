package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// PlatformDigestVersion is the first record of PlatformDigest's input: a
// change of the form below gets a new version, and so a new digest.
const PlatformDigestVersion = "potluck-engine-platform-digest/1"

// PlatformDigest is the sha256 (64 lower-case hex digits) of the files a
// package holds for one platform: the bytes a program role runs on a node
// of that platform. It leaves out what does not run there: the engine and
// build names, the image, the tools and the script library, so two builds
// that differ only in those (a library-only release under a new build
// name) have the same digest, and any change of a file of the platform
// changes it. ok is false when the package has no files for platform.
//
// The input is a sequence of records, each the JSON array encoding
// (encoding/json, no spaces) of a list of strings followed by "\n":
//
//	["potluck-engine-platform-digest/1"]
//	["file", <path>, <sha256>, <size>, <mode>]   every file, sorted by path
//
// sha256 is lower-case hex; size is decimal; mode is the octal permission
// with four digits ("0755"; a mode engine.json leaves out is "0644", as
// File.Perm reads it). Paths sort as byte strings. (The record form is
// BuildDigest's on the engine build tags branch.)
func PlatformDigest(p Package, platform string) (string, bool) {
	files, ok := p.Platforms[platform]
	if !ok || len(files) == 0 {
		return "", false
	}
	h := sha256.New()
	rec := func(fields ...string) {
		b, _ := json.Marshal(fields) // a []string always encodes
		h.Write(b)
		h.Write([]byte{'\n'})
	}
	fs := append([]File(nil), files...)
	sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
	rec(PlatformDigestVersion)
	for _, f := range fs {
		rec("file", f.Path, strings.ToLower(f.SHA256), fmt.Sprint(f.Size), fmt.Sprintf("%04o", uint32(f.Perm())))
	}
	return hex.EncodeToString(h.Sum(nil)), true
}
