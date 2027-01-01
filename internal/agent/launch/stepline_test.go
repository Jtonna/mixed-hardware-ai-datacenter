package launch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/enginesets"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Every launch that asks for its engine set logs one step line: whether the
// set was held or fetched, or why it could not be had.
func TestProgramsStepLine(t *testing.T) {
	const line = `level=%s msg="load step" step=programs launch_id=ln-1 outcome=%s took_s=0`
	for _, c := range []struct {
		name    string
		fetched bool
		err     error
		want    string
	}{
		{"held", false, nil, fmt.Sprintf(line, "INFO", "ok") + " programs=held engine=eng build=b1 bytes=4096\n"},
		{"fetched", true, nil, fmt.Sprintf(line, "INFO", "ok") + " programs=fetched engine=eng build=b1 bytes=4096\n"},
		{"failed fetch", true, fmt.Errorf("%w: manifest: HTTP 404", enginesets.ErrNotHeld),
			fmt.Sprintf(line, "WARN", "failed") + ` reason="` + enginesets.ErrNotHeld.Error() + `: manifest: HTTP 404" programs=fetched engine=eng build=b1` + "\n"},
		{"held but not usable", false, fmt.Errorf("%w: still in use", enginesets.ErrNotHeld),
			fmt.Sprintf(line, "WARN", "failed") + ` reason="` + enginesets.ErrNotHeld.Error() + `: still in use" programs=held engine=eng build=b1` + "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGeneric(t, false)
			s := g.sets.sets["eng/b1"]
			s.Bytes = 4096
			g.sets.sets["eng/b1"] = s
			g.sets.fetched, g.sets.err = c.fetched, c.err
			g.writeModel("m.gguf")
			_, ref := g.m.Start(context.Background(), engineReq("ln-1"))
			if (ref != nil) != (c.err != nil) || ref != nil && ref.Body.Reason != agentproto.ReasonEngineNotHeld {
				t.Fatalf("start: %+v", ref)
			}
			log := g.logs.String()
			if strings.Count(log, `msg="load step"`) != 1 || !strings.Contains(log, c.want) {
				t.Fatalf("want one line\n%s\nin\n%s", c.want, log)
			}
			g.noKey("the log", log)
		})
	}
}

// The reason of a failed fetch names no machine (not in the URL, not in the
// name that was looked up, not as an address), no path and nothing an HTTP
// answer said; and it has a bound.
func TestStepReasonNamesNoMachine(t *testing.T) {
	for in, want := range map[string]string{
		`manifest: Get "http://box-7.example:50050/api/pool/engines/eng/b1/manifest": dial tcp: lookup box-7.example on 192.0.2.53:53: no such host`: `manifest: Get "[address]": dial tcp: lookup [address]: no such host`,
		`manifest: Get "http://box-7:50050/x": dial tcp: lookup box-7: i/o timeout`:                                                                  `manifest: Get "[address]": dial tcp: lookup [address]: i/o timeout`,
		`Get "http://192.0.2.9:50050/x": dial tcp 192.0.2.9:50050: connect: connection refused`:                                                      `Get "[address]": dial tcp [address]: connect: connection refused`,
		`read tcp [fd00::2]:4000->[fd00::9]:50050: connection reset by peer`:                                                                         `read tcp [address]->[address]: connection reset by peer`,
		"bin/serve: sha256 does not match":                                                                                                  "bin/serve: sha256 does not match",
		"engine set not held: mkdir /srv/someone/engines: not a directory":                                                                  "engine set not held: mkdir [path]: not a directory",
		"rename /srv/some one/eng/b1.part /srv/some one/eng/b1: file exists":                                                                "rename [path]: file exists",
		"not enough free space in /srv/engines: need 900 MiB, have 20 MiB":                                                                  "not enough free space in [path]: need 900 MiB, have 20 MiB",
		"bin/serve: GET /api/pool/engines/eng/b1/files/linux/bin/serve: HTTP 502: upstream box-7.example said no\nsee http://box-7.example": "bin/serve: GET [path]: HTTP 502",
		"eng/b1 does not verify for this node, and a launch still uses it":                                                                  "eng/b1 does not verify for this node, and a launch still uses it",
	} {
		if got := stepReason(errors.New(in)); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}
	if n := len([]rune(stepReason(errors.New(strings.Repeat("é", 1000))))); n != maxStepReason {
		t.Errorf("a long reason has %d characters, want %d", n, maxStepReason)
	}
}
