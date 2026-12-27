// Package enginepkg writes engine packages (docs/engine-packages.md) for
// tests and local proofs: it lays out the files and writes an engine.json
// with their hashes and sizes, ready for enginestore.Dir.Import.
package enginepkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"sort"
)

// Spec is one package. Platforms and Tools map a platform key to its files
// (path relative to the platform folder -> content); Lib maps a file name
// under lib/ to its content. Programs and tools are written with mode 0755.
type Spec struct {
	Engine, Build string
	Runtime       string // "program" (default) or "container"
	Image         string // container: repo@sha256:<64 hex>
	Platforms     map[string]map[string][]byte
	Tools         map[string]map[string][]byte
	Lib           map[string][]byte
}

type file struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode,omitempty"`
}

type platform struct {
	Files []file `json:"files"`
}

// Write lays out s under dir (made when missing) and writes its engine.json.
func Write(dir string, s Spec) error {
	rt := s.Runtime
	if rt == "" {
		rt = "program"
	}
	m := map[string]any{"schema": 1, "engine": s.Engine, "build": s.Build, "runtime": rt}
	put := func(folder string, files map[string][]byte, mode string) ([]file, error) {
		var out []file
		names := make([]string, 0, len(files))
		for n := range files {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			p := filepath.Join(dir, filepath.FromSlash(path.Join(folder, n)))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, files[n], 0o755); err != nil {
				return nil, err
			}
			sum := sha256.Sum256(files[n])
			out = append(out, file{Path: n, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(files[n])), Mode: mode})
		}
		return out, nil
	}
	if len(s.Platforms) > 0 {
		ps := map[string]platform{}
		for k, files := range s.Platforms {
			fs, err := put(k, files, "0755")
			if err != nil {
				return err
			}
			ps[k] = platform{Files: fs}
		}
		m["platforms"] = ps
	}
	if s.Image != "" {
		m["image"] = map[string]string{"ref": s.Image}
	}
	if len(s.Tools) > 0 {
		ts := map[string]platform{}
		for k, files := range s.Tools {
			fs, err := put(path.Join("tools", k), files, "0755")
			if err != nil {
				return err
			}
			ts[k] = platform{Files: fs}
		}
		m["tools"] = ts
	}
	if len(s.Lib) > 0 {
		fs, err := put("lib", s.Lib, "")
		if err != nil {
			return err
		}
		var lib []map[string]string
		for _, f := range fs {
			lib = append(lib, map[string]string{"path": "lib/" + f.Path, "sha256": f.SHA256})
		}
		m["lib"] = lib
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "engine.json"), b, 0o644)
}
