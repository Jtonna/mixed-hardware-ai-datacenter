package engine

import (
	"fmt"
	"sort"
	"sync"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
)

// Names of the built-in engines.
const (
	Llama   = "llama"
	Generic = "generic"
)

var (
	regMu sync.RWMutex
	reg   = map[string]Engine{}
)

// Register adds e under e.Name(). A second engine of the same name panics.
func Register(e Engine) {
	regMu.Lock()
	defer regMu.Unlock()
	n := e.Name()
	if _, dup := reg[n]; dup {
		panic(fmt.Sprintf("engine: %q registered twice", n))
	}
	reg[n] = e
}

// Lookup is the registered engine of that name.
func Lookup(name string) (Engine, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	e, ok := reg[name]
	return e, ok
}

// Names are the registered engines' names, sorted.
func Names() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(reg))
	for n := range reg {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// DefaultFor is the engine a profile of kind k runs with when it names
// none: generic for kind: command, llama otherwise (kind: llama, and the
// empty kind, which the arg builders have always treated as llama).
func DefaultFor(k core.Kind) string {
	if k == core.KindCommand {
		return Generic
	}
	return Llama
}

// NameOf is the engine p runs with: its engine field, else DefaultFor its
// kind.
func NameOf(p core.Profile) string {
	if p.Engine != "" {
		return p.Engine
	}
	return DefaultFor(p.Kind)
}

// For is the engine p runs with. A validated configuration names only
// registered engines; an unregistered one is a programming error and panics.
func For(p core.Profile) Engine {
	n := NameOf(p)
	e, ok := Lookup(n)
	if !ok {
		panic(fmt.Sprintf("engine: profile %q runs with engine %q, which is not registered", p.Name, n))
	}
	return e
}
