package main

import (
	"fmt"
	"slices"
	"strings"
)

// The scheduler no longer runs kind: llama profiles, so nothing is left to
// make a twin of, or to compare one with. The commands that did refuse here,
// with the reason, before they read a flag.

// removed says whether cmd worked on kind: llama profiles; of plan, all but
// plan --figures did.
func removed(cmd string, args []string) bool {
	switch cmd {
	case "make", "swap", "unswap", "record", "compare":
		return true
	case "plan":
		return !slices.ContainsFunc(args, func(a string) bool {
			f, _, _ := strings.Cut(strings.TrimPrefix(a, "-"), "=")
			return f == "-figures" || f == "figures" && a != f
		})
	}
	return false
}

// removedErr is the one sentence of a removed command.
func removedErr(cmd string) error {
	return fmt.Errorf("refused: twin %s works on kind: llama profiles, which this version of Potluck does not run: make a new profile with twin profile new, and new figures with twin figures", cmd)
}
