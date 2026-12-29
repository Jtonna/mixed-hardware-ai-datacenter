package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// BuildDigestVersion is the first record of BuildDigest's input: a change
// of the form below gets a new version, and so a new digest for every
// build.
const BuildDigestVersion = "potluck-engine-build-digest/1"

// BuildDigest is the sha256 (64 lower-case hex digits) of everything a
// package is: its name, runtime and image, and every file of every
// platform, of every tools platform and of its lib. Two packages with the
// same digest hold the same bytes everywhere, so any import, merge or
// re-import that changes any file changes it. A build name alone does not
// pin bytes: a build that is not active and not in use can be removed and
// imported again with other content under the same name, and a merge adds
// a platform to a build in use (keyless API writes).
//
// The input is a sequence of records, each the JSON array encoding
// (encoding/json, no spaces) of a list of strings followed by "\n", in
// this order:
//
//	["potluck-engine-build-digest/1"]
//	["package", <engine>, <build>, <runtime>, <image>]
//	["platform", <key>, <path>, <sha256>, <size>, <mode>]   every platform key, sorted; its files sorted by path
//	["tools", <key>, <path>, <sha256>, <size>, <mode>]      every tools key, sorted; its files sorted by path
//	["lib", <path>, <sha256>]                               every lib file, sorted by path
//
// sha256 is lower-case hex; size is decimal; mode is the octal permission
// with four digits ("0755"; a mode engine.json leaves out is "0644", as
// File.Perm reads it); a lib file's sha256 is that of its content. Keys
// and paths sort as byte strings.
func BuildDigest(p Package) string {
	h := sha256.New()
	rec := func(fields ...string) {
		b, _ := json.Marshal(fields) // a []string always encodes
		h.Write(b)
		h.Write([]byte{'\n'})
	}
	files := func(kind string, set map[string][]File) {
		keys := make([]string, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fs := append([]File(nil), set[k]...)
			sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
			for _, f := range fs {
				rec(kind, k, f.Path, strings.ToLower(f.SHA256), fmt.Sprint(f.Size), fmt.Sprintf("%04o", uint32(f.Perm())))
			}
		}
	}
	rec(BuildDigestVersion)
	rec("package", p.Engine, p.Build, p.Runtime, p.Image)
	files("platform", p.Platforms)
	files("tools", p.Tools)
	libs := make([]string, 0, len(p.Lib))
	for path := range p.Lib {
		libs = append(libs, path)
	}
	sort.Strings(libs)
	for _, path := range libs {
		s := sha256.Sum256(p.Lib[path])
		rec("lib", path, hex.EncodeToString(s[:]))
	}
	return hex.EncodeToString(h.Sum(nil))
}
