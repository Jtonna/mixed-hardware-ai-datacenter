package main

import (
	"context"
	"fmt"
	"strings"
)

// BodyStamp ties a measurement (a plan comparison, a capture, an ask) to
// the profile bodies it measured: P's and its twin's body hash and the
// configuration revision, read from the export when the measurement was
// made. record takes a measurement only while both bodies are still the
// ones stamped (release review MF1): a profile edited after its capture
// would otherwise be swapped for the twin of its old body, and the edit
// silently dropped.
type BodyStamp struct {
	Revision      int64  `json:"revision"`
	Profile       string `json:"profile"`        // P
	ProfileSHA256 string `json:"profile_sha256"` // bodyHash of P, "" when P did not exist
	TwinSHA256    string `json:"twin_sha256"`    // bodyHash of P--script, "" when it did not exist
}

// baseName is P for P or P--script.
func baseName(profile string) string { return strings.TrimSuffix(profile, TwinSuffix) }

// stampOf is the stamp of profile's pair (P and P--script) in ex.
func stampOf(ex *Export, profile string) *BodyStamp {
	p := baseName(profile)
	s := &BodyStamp{Revision: ex.Revision, Profile: p}
	if b, ok := ex.Profiles[p]; ok {
		s.ProfileSHA256 = bodyHash(b)
	}
	if b, ok := ex.Profiles[p+TwinSuffix]; ok {
		s.TwinSHA256 = bodyHash(b)
	}
	return s
}

// stampNow reads the export and stamps profile's pair. Read it before the
// status a measurement uses: a body edited in between then makes the
// instance stale (refused) or the stamp old (record refuses).
func stampNow(ctx context.Context, c *Client, profile string) (*BodyStamp, error) {
	ex, err := c.Export(ctx)
	if err != nil {
		return nil, err
	}
	s := stampOf(ex, profile)
	if (profile == s.Profile && s.ProfileSHA256 == "") || (profile != s.Profile && s.TwinSHA256 == "") {
		return nil, fmt.Errorf("refused: no profile %s in the configuration", profile)
	}
	return s, nil
}

// checkBodies refuses a measurement whose stamp is not of P's pair as it
// is now (pHash, tHash: the bodies record hashes).
func (s *BodyStamp) checkBodies(what, p, pHash, tHash string) error {
	switch {
	case s == nil:
		return fmt.Errorf("refused: %s carries no profile body hashes (made by an older twin tool): measure it again", what)
	case s.Profile != p:
		return fmt.Errorf("refused: %s measured %s's pair, not %s's", what, s.Profile, p)
	case s.ProfileSHA256 != pHash || s.TwinSHA256 != tHash:
		var moved []string
		if s.ProfileSHA256 != pHash {
			moved = append(moved, p)
		}
		if s.TwinSHA256 != tHash {
			moved = append(moved, p+TwinSuffix)
		}
		return fmt.Errorf("refused: %s was made on other bodies (revision %d): %s changed after it; measure it again", what, s.Revision, strings.Join(moved, " and "))
	}
	return nil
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
