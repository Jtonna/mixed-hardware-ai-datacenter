package llama_test

import (
	"path/filepath"
	"strings"
	"testing"

	"go.starlark.net/starlark"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/enginepkg"
)

// TestServerRoleRendersLikeTheGoChild: for every profile, variant and
// placement, the llama-server the Go path started on the scheduler's machine
// against the same llama-server as a script role there: the library's
// server_args, rendered by the scheduler's local launcher (placeholders
// expanded, the program a verified file of the engine store). Same argv
// after the program, same env, same errors.
func TestServerRoleRendersLikeTheGoChild(t *testing.T) {
	g, th := loadLib(t)
	cases := profileCases(t)
	src := filepath.Join(t.TempDir(), "pkg")
	const plat = "scheduler-test"
	if err := enginepkg.Write(src, enginepkg.Spec{Engine: "llama", Build: "r4", Platforms: map[string]map[string][]byte{
		plat: {"llama-server": []byte("not run")}}}); err != nil {
		t.Fatal(err)
	}
	st := enginestore.Open(t.TempDir())
	ref, err := st.Import(src)
	if err != nil {
		t.Fatal(err)
	}
	ll := &scheduler.LocalLaunch{Engines: st, Platform: plat, Allowed: map[enginestore.Ref]string{}}
	if e, ok := scheduler.LocalEntry(st, ref, plat); ok {
		_, ll.Allowed[ref], _ = strings.Cut(e, "@")
	}
	fn := g["server_args"]
	gos := openGo(t, "server-role")
	var d diffs
	rendered := 0
	for _, c := range cases {
		prof, cl := profDict(c.p), clDict(c.cl)
		// the scheduler's models folder is the launcher's, never the script's
		// (server_args passes MODELS): the Go path's models_dir here
		ll.ModelsDir = c.cl.ModelsDir
		ll.FilePath = func(rel string) (string, bool) { return filepath.Join(c.cl.ModelsDir, rel), true }
		for _, pc := range placements() {
			pl := pc.Placement
			w := c.String() + " | " + pc.Name
			a := gos.says(t, w, liveServer(liveOf(t, c), pl)...)
			v, err := starlark.Call(th, fn, starlark.Tuple{toStar(prof), toStar(plDict(pl)), toStar(cl)}, nil)
			if err != nil {
				t.Fatalf("%s: server_args: %v", w, err)
			}
			r := v.(starlark.Tuple)
			libErr := string(r[2].(starlark.String))
			d.check(w, "error", a[0], libErr)
			if a[0] != "" || libErr != "" {
				continue
			}
			spec := agentproto.GenericSpec{Engine: "llama", Build: "r4", Runtime: agentproto.RuntimeProgram, Program: "llama-server",
				HealthPath: "/health", APIKey: "k-0123456789abcdef", Env: map[string]string{}}
			for _, a := range fromStar(r[0]).([]any) {
				spec.Args = append(spec.Args, a.(string))
			}
			for _, item := range r[1].(*starlark.Dict).Items() {
				spec.Env[string(item[0].(starlark.String))] = string(item[1].(starlark.String))
			}
			out, err := ll.Render(spec, 41000, "/keys/1-host.key")
			if err != nil {
				t.Fatalf("%s: render: %v", w, err)
			}
			rendered++
			d.check(w, "argv after the program", a[1], out.Argv[1:])
			d.check(w, "program", "llama-server", filepath.Base(out.Argv[0]))
			d.check(w, "env", a[2], out.Env)
		}
	}
	t.Logf("%d placements rendered", rendered)
	if rendered < 2054 { // what the committed inputs give
		t.Fatalf("only %d placements rendered: the input shrank", rendered)
	}
	d.report(t, 8754)
}
