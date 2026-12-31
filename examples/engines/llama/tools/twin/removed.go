package main

import (
	"context"
	"fmt"
	"strings"
)

// The scheduler no longer runs kind: llama profiles, so nothing is left to
// make a twin of, or to compare one with. The commands that did refuse
// here. Their code, and the tests of it, go with the built-in profiles' own
// code; until then only the tests turn them on.

// withBuiltins turns the old commands on, and with them the model test of
// P--script against its original P. Tests only.
var withBuiltins = false

// removedCommands are the commands that need a kind: llama profile.
var removedCommands = map[string]bool{"make": true, "plan": true, "swap": true, "unswap": true, "record": true, "compare": true}

// removedErr is the one sentence of a removed command.
func removedErr(cmd string) error {
	return fmt.Errorf("refused: twin %s works on kind: llama profiles, which this version of Potluck does not run: make a new profile with twin profile new, and new figures with twin figures", cmd)
}

// testTarget is what twin test runs: the script profile name itself, pinned
// to a build whose library is this tool's and with figures that hold for
// it. twin is the profile to load, model its model file.
func testTarget(ctx context.Context, c *Client, cfg *Config, eng Engines, name string) (twin, model string, err error) {
	body := cfg.Profiles[name]
	switch {
	case body == nil:
		return "", "", refuse("no profile %s", name)
	case kindOf(body) != "script":
		return "", "", refuse("%s is kind %s: twin test loads a kind: script profile", name, kindOf(body))
	}
	build, opts := str(obj(body["engines"])["llama"]), obj(body["options"])
	if build == "" {
		return "", "", refuse("%s pins no llama build", name)
	}
	made, recorded := str(opts["figures_build"]), str(opts["figures_digests"])
	if made == "" || recorded == "" {
		return "", "", refuse("%s has no figures yet: run twin figures %s --apply", name, name)
	}
	programs, ok := eng.Builds[build]
	if !ok {
		return "", "", refuse("llama build %s is not in the engine store", build)
	}
	if ok, why := figuresHold(recorded, programs, made, build); !ok {
		return "", "", refuse("%s (twin figures %s --apply)", strings.TrimSuffix(why, ": make the twin again"), name)
	}
	if err := sameLibrary(ctx, c, build); err != nil {
		return "", "", err
	}
	return name, str(opts["model"]), nil
}
