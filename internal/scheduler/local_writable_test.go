package scheduler

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// pkgStore is an engine store holding one package (only Get and List are
// used).
type pkgStore struct {
	enginestore.Store
	p enginestore.Package
}

func (s pkgStore) Get(r enginestore.Ref) (enginestore.Package, bool) { return s.p, r == s.p.Ref }
func (s pkgStore) List() []enginestore.Package                       { return []enginestore.Package{s.p} }

// A pinned build with a file writable by group or others is refused: the
// roles' user could rewrite a library beside the program, or a tool, and
// the next start would load it (second-round review S1). The refusal names
// the file and its mode; the pinned digest matches, so only the mode check
// refuses it.
func TestLocalLaunch_WritableFileInBuildRefused(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name, want string
		p          enginestore.Package
	}{
		{"platform lib 0666", "scheduler-test/libggml.so mode 0666", enginestore.Package{
			Platforms: map[string][]enginestore.File{"scheduler-test": {
				{Path: "server", SHA256: sum, Size: 1, Mode: "0755"},
				{Path: "libggml.so", SHA256: sum, Size: 1, Mode: "0666"}}}}},
		{"other platform 0775", "linux-x86_64/rpc mode 0775", enginestore.Package{
			Platforms: map[string][]enginestore.File{"scheduler-test": {{Path: "server", SHA256: sum, Size: 1, Mode: "0755"}},
				"linux-x86_64": {{Path: "rpc", SHA256: sum, Size: 1, Mode: "0775"}}}}},
		{"tool 0757", "tools/linux-x86_64/fit mode 0757", enginestore.Package{
			Platforms: map[string][]enginestore.File{"scheduler-test": {{Path: "server", SHA256: sum, Size: 1, Mode: "0755"}}},
			Tools:     map[string][]enginestore.File{"linux-x86_64": {{Path: "fit", SHA256: sum, Size: 1, Mode: "0757"}}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := c.p
			p.Ref, p.Runtime = enginestore.Ref{Engine: "loc", Build: "b1"}, agentproto.RuntimeProgram
			l := &LocalLaunch{Platform: "scheduler-test", Engines: pkgStore{p: p},
				Allowed: map[enginestore.Ref]string{p.Ref: "sha256:" + enginestore.BuildDigest(p)}}
			why := l.allows(p.Ref)
			if !strings.Contains(why, c.want) || !strings.Contains(why, "writable") {
				t.Fatalf("allows = %q, want a refusal naming %q as writable", why, c.want)
			}
		})
	}
	// the same build with 0755/0644 modes is allowed
	p := enginestore.Package{Ref: enginestore.Ref{Engine: "loc", Build: "b1"}, Runtime: agentproto.RuntimeProgram,
		Platforms: map[string][]enginestore.File{"scheduler-test": {{Path: "server", SHA256: sum, Size: 1, Mode: "0755"},
			{Path: "libggml.so", SHA256: sum, Size: 1, Mode: "0644"}, {Path: "README", SHA256: sum, Size: 1}}}}
	l := &LocalLaunch{Platform: "scheduler-test", Engines: pkgStore{p: p},
		Allowed: map[enginestore.Ref]string{p.Ref: "sha256:" + enginestore.BuildDigest(p)}}
	if why := l.allows(p.Ref); why != "" {
		t.Fatalf("allows = %q for a build without writable files", why)
	}
}
