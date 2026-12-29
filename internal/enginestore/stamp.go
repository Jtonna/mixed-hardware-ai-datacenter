package enginestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// Verification stamps. Every file of a package is hashed in full when it is
// imported. Hashing every file of every package again each time the store is
// opened would delay every scheduler start by the time it takes to read the
// whole store (engine builds can be hundreds of MiB each), so a full
// verification leaves a stamp: for each listed program and tool file, the
// size and modification time it had when its sha256 was checked, plus the
// sha256 of the engine.json it was checked against. At the next open a file
// whose size and modification time still match its stamp, under the same
// engine.json and the same listed sha256, is trusted without hashing; any
// other file is hashed again, and a package with a file that fails is refused
// as before. Every other check (manifest rules, file types, nothing unlisted,
// lib files, which are small and always hashed) runs at every open.
//
// A stamp is not a defence against someone who can write the store: such a
// person can also rewrite engine.json. It catches what a store suffers in
// practice: a truncated copy, a replaced file, a restore from elsewhere. The
// agents check every file's sha256 again on fetch, whatever the store trusted.
//
// Stamps live outside the package folders, at <root>/.verified/<engine>/<build>.json
// (names starting with a dot are never engines), so a package folder still
// holds exactly the files its engine.json lists.

const stampDir = ".verified"

// stampSchema is bumped when the stamp format changes; another schema is ignored.
const stampSchema = 1

type stampFile struct {
	Schema   int                  `json:"schema"`
	Manifest string               `json:"manifest_sha256"`
	Files    map[string]stampItem `json:"files"` // package-relative slash path -> stamp
}

type stampItem struct {
	Size    int64  `json:"size"`
	ModNano int64  `json:"mtime_ns"`
	SHA256  string `json:"sha256"`
}

// hashedFiles counts files hashed in full by verifyOne (tests read it).
var hashedFiles atomic.Int64

func (d *Dir) stampPath(ref Ref) string {
	return filepath.Join(d.root, stampDir, ref.Engine, ref.Build+".json")
}

// readStamp returns the stamp of ref, or nil when there is none, it is
// unreadable, or it was made under another engine.json.
func (d *Dir) readStamp(ref Ref, manifestSHA string) map[string]stampItem {
	if d.root == "" {
		return nil
	}
	b, err := readLimited(d.stampPath(ref), maxManifestBytes)
	if err != nil {
		return nil
	}
	var s stampFile
	if json.Unmarshal(b, &s) != nil || s.Schema != stampSchema || s.Manifest != manifestSHA {
		return nil
	}
	return s.Files
}

// writeStamp records a full verification. A stamp that cannot be written only
// costs a full verification at the next open.
func (d *Dir) writeStamp(ref Ref, manifestSHA string, files map[string]stampItem) error {
	if d.root == "" {
		return ErrNoRoot
	}
	b, err := json.MarshalIndent(stampFile{Schema: stampSchema, Manifest: manifestSHA, Files: files}, "", " ")
	if err != nil {
		return err
	}
	p := d.stampPath(ref)
	if err := os.MkdirAll(filepath.Dir(p), storePrivateMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".stamp-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func (d *Dir) removeStamp(ref Ref) {
	if d.root != "" {
		os.Remove(d.stampPath(ref))
	}
}

// seedStamps hands the files of a verified package to openVerified's memory,
// so serving a file trusts the same size and modification time.
func (d *Dir) seedStamps(ref Ref, files map[string]stampItem) {
	root := d.pkgRoot(ref)
	d.vmu.Lock()
	defer d.vmu.Unlock()
	for rel, s := range files {
		d.verified[filepath.Join(root, filepath.FromSlash(rel))] = verifiedStamp{size: s.Size, mod: time.Unix(0, s.ModNano), sha: s.SHA256}
	}
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
