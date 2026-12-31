package main

import (
	"context"
	"fmt"
)

// BodyStamp ties a measurement (a capture, an ask) to the profile body it
// measured: the body's hash and the configuration revision, read from the
// export when the measurement was made.
type BodyStamp struct {
	Revision      int64  `json:"revision"`
	Profile       string `json:"profile"`
	ProfileSHA256 string `json:"profile_sha256"` // bodyHash
}

// stampNow reads the export and stamps profile. Read it before the status a
// measurement uses: a body edited in between then makes the instance stale
// (refused).
func stampNow(ctx context.Context, c *Client, profile string) (*BodyStamp, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	b, ok := ex.Profiles[profile]
	if !ok {
		return nil, fmt.Errorf("refused: no profile %s in the configuration", profile)
	}
	return &BodyStamp{Revision: ex.Revision, Profile: profile, ProfileSHA256: bodyHash(b)}, nil
}

// notStale refuses an instance that runs an older body of its profile:
// the scheduler marks it stale_profile when the profile changed after the
// instance started, and its launch then is not the body's.
func notStale(profile string, in map[string]any) error {
	if in != nil && in["stale_profile"] == true {
		return fmt.Errorf("refused: the loaded %s started before its profile was changed (stale_profile): it runs the old body; unload it and load it again before measuring", profile)
	}
	return nil
}
