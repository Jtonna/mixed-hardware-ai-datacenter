// Package enginegolden holds the byte-identity gate of the engine seam: a
// test that records, for every profile of a profiles input, the exact
// command lines, host launch arguments and projection arguments the code
// produces on a fixed set of synthetic placements, and compares them with
// golden files.
//
// The committed input is testdata/fixture-profiles.json; its goldens are in
// testdata/fixture.golden.json. A second input, not committed, is a profiles
// export of a running scheduler (GET /api/config/export, GET /api/config or
// GET /api/config/profiles): set POTLUCK_GOLDEN_PROFILES to its path and
// POTLUCK_GOLDEN_DIR to a folder for its goldens.
//
//	# generate (on the commit that holds the harness and the unrefactored code)
//	POTLUCK_GOLDEN_UPDATE=1 POTLUCK_GOLDEN_PROFILES=/path/export.json POTLUCK_GOLDEN_DIR=/path/goldens \
//	    go test ./internal/engine/enginegolden -run TestGolden -count=1
//	# compare (on any later commit)
//	POTLUCK_GOLDEN_PROFILES=/path/export.json POTLUCK_GOLDEN_DIR=/path/goldens \
//	    go test ./internal/engine/enginegolden -run TestGolden -count=1
//
// POTLUCK_GOLDEN_UPDATE=1 alone regenerates the committed fixture goldens.
// The code under test is called through adapter_test.go only, so a change
// of where that code lives changes the adapter and never the goldens.
package enginegolden
