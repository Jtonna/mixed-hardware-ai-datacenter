package main

import (
	"fmt"
	"testing"
)

// tbShim lets a test helper (progtree.Write wants a testing.TB) run inside a
// normal program. The embedded interface is nil: only the methods below are
// implemented, and the helper calls nothing else.
type tbShim struct{ testing.TB }

func (*tbShim) Helper()        {}
func (*tbShim) Fatal(a ...any) { panic(fmt.Sprint(a...)) }
