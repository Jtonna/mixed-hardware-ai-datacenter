package main

import (
	"context"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
)

// The tool renders Go's launch with its own copy of the scheduler's code
// (launch.go), so a model test and a swap on one need the tool of the
// commit the scheduler runs. GET /api/about reports the scheduler's
// version, which the release build ends with the commit
// (deploy/scripts/release/build.sh: <label>-<short commit>).

// Commit is the commit the tool was built from, set with
// -ldflags "-X main.Commit=<commit>". Empty: the one go build records in a
// clean clone.
var Commit = ""

var (
	fullCommit = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	// a version that is or ends in a commit: <label>-<commit>, or git
	// describe's <tag>-<n>-g<commit>
	versionCommit = regexp.MustCompile(`^(?:.*-)?g?([0-9a-f]{7,40})$`)
)

func toolCommit() (string, error) {
	bi, _ := debug.ReadBuildInfo()
	return commitOf(Commit, bi)
}

func commitOf(stamped string, bi *debug.BuildInfo) (string, error) {
	const how = "build it in a clean clone, or with -ldflags \"-X main.Commit=<commit>\""
	if stamped != "" {
		if !fullCommit.MatchString(stamped) {
			return "", refuse("this twin tool is stamped with %q, which is not a commit: %s", stamped, how)
		}
		return stamped, nil
	}
	rev, modified := "", false
	if bi != nil {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
	}
	switch {
	case !fullCommit.MatchString(rev):
		return "", refuse("this twin tool does not know the commit it was built from: %s", how)
	case modified:
		return "", refuse("this twin tool was built from commit %s with changes: %s", rev, how)
	}
	return rev, nil
}

// sameCommit refuses unless the scheduler runs the commit the tool was
// built from.
func sameCommit(ctx context.Context, c *Client) error {
	ours, err := toolCommit()
	if err != nil {
		return err
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := c.Do(ctx, "GET", "/api/about", nil, nil, nil, &v); err != nil {
		return fmt.Errorf("the scheduler's version: %w", err)
	}
	m := versionCommit.FindStringSubmatch(v.Version)
	if m == nil {
		return refuse("the scheduler's version %q names no commit, so it cannot be held against this twin tool's commit %s", v.Version, ours)
	}
	if theirs := m[1]; !strings.HasPrefix(ours, theirs) && !strings.HasPrefix(theirs, ours) {
		return refuse("the scheduler runs commit %s (version %s), this twin tool was built from commit %s: build the tool from the scheduler's commit", theirs, v.Version, ours)
	}
	return nil
}
