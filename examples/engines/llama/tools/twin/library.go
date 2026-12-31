package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/lib"
)

// The tool learns which cluster settings a twin's library code reads from
// the llama.star it was built with (cltable). The profile runs the copy of
// the build it pins. With another copy there, a setting only that one reads
// would be missing from the profile's table with nothing to say so. So
// profile new, figures and test hold the two copies together by sha256 and
// refuse when they differ, and a capture says that it could not check.

// libraryFile is the library's name in an engine build (lib/llama.star in
// the package).
const libraryFile = "llama.star"

// toolLibrary is the sha256 of the library this tool was built with.
func toolLibrary() string {
	h := sha256.Sum256([]byte(lib.Llama))
	return hex.EncodeToString(h[:])
}

// buildLibrary is the sha256 of a llama build's library, from
// GET /api/engines/llama/{build}.
func (c *Client) buildLibrary(ctx context.Context, build string) (string, error) {
	var v struct {
		Lib []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"lib"`
	}
	err := c.Do(ctx, "GET", "/api/engines/llama/"+url.PathEscape(build), nil, nil, nil, &v)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return "", refuse("llama build %s is not in the engine store: its lib/%s cannot be checked against this tool's", build, libraryFile)
	}
	if err != nil {
		return "", fmt.Errorf("the library of llama build %s: %w", build, err)
	}
	for _, f := range v.Lib {
		if f.Path == libraryFile && f.SHA256 != "" {
			return f.SHA256, nil
		}
	}
	return "", refuse("llama build %s carries no lib/%s: a twin has no library to load there", build, libraryFile)
}

// sameLibrary refuses a build whose library is not the tool's, byte for
// byte.
func sameLibrary(ctx context.Context, c *Client, build string) error {
	theirs, err := c.buildLibrary(ctx, build)
	if err != nil {
		return err
	}
	if ours := toolLibrary(); theirs != ours {
		return refuse("llama build %s carries lib/%s sha256 %s, this twin tool was built with sha256 %s: it cannot tell which cluster settings that build's library reads; use a twin tool and an engine package built from the same commit",
			build, libraryFile, theirs, ours)
	}
	return nil
}

// launchBuild is the llama build a load of the script profile body runs:
// its pin, else the build option of an old twin, "" when the active build.
func launchBuild(body map[string]any) string {
	if b := str(obj(body["engines"])["llama"]); b != "" {
		return b
	}
	return str(obj(body["options"])["build"])
}

// twinLibrary is sameLibrary for the build the profile name (body) runs;
// nil for a profile that is not kind script.
func twinLibrary(ctx context.Context, c *Client, name string, body map[string]any) error {
	if kindOf(body) != "script" {
		return nil
	}
	build := launchBuild(body)
	if build == "" {
		eng, err := c.Engines(ctx, "llama")
		if err != nil {
			return err
		}
		if build = eng.Active; build == "" {
			return refuse("%s pins no llama build and none is active: its library cannot be checked", name)
		}
	}
	if err := sameLibrary(ctx, c, build); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
