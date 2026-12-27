// Package enginestore keeps engine packages: versioned sets of programs (or a
// container image reference) plus an optional script library, stored under
// <root>/<engine>/<build>/ and described by an engine.json (docs/engine-packages.md).
//
// Potluck's core does not know what an engine is. It asks the store for the
// packages it holds, which build is active for an engine, and for the verified
// bytes of a file. Every listed file is checked against its sha256 when a
// package is imported. When the store is scanned and when a file is opened, a
// file unchanged in size and modification time since a full check is trusted
// by its stamp (stamp.go); any other file is hashed again. A
// package that fails any check is refused whole and reported in Problems; it
// never stops Potluck from starting.
package enginestore
