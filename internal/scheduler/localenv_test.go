package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// A role on the scheduler's machine may not set a variable that makes the
// loader, libc or an interpreter load other code, nor point a path from
// {engine_dir} out of its platform folder, nor name the engine store (the
// R4 pre-review's bypass, finding 1b): refused at the plan check and at the
// start. The variables engines need still pass.
func TestLocalLaunch_LoaderEnvRefused(t *testing.T) {
	st := localStore(t)
	l := newLocalLaunch(t, st)
	refused := map[string]string{
		"LD_PRELOAD":                     "{engine_dir}/hook.so",
		"LD_LIBRARY_PATH":                "{engine_dir}",
		"ld_audit":                       "x",
		"GLIBC_TUNABLES":                 "glibc.malloc.check=3",
		"GCONV_PATH":                     "{engine_dir}",
		"LOCPATH":                        "x",
		"NLSPATH":                        "x",
		"MALLOC_ARENA_MAX":               "1",
		"TMPDIR":                         "/tmp",
		"PATH":                           "/x",
		"HOME":                           "/x",
		"LC_ALL":                         "C",
		"PYTHONPATH":                     "x",
		"PYTHONSTARTUP":                  "x",
		"BASH_ENV":                       "x",
		"NODE_OPTIONS":                   "--require x",
		"VK_ICD_FILENAMES":               "x",
		"VK_INSTANCE_LAYERS":             "x",
		"OCL_ICD_VENDORS":                "x",
		"CUDA_INJECTION64_PATH":          "x",
		"__EGL_VENDOR_LIBRARY_FILENAMES": "x",
		"GGML_BACKEND_PATH":              "x",
		"ANY_PLUGIN_DIR":                 "x",
		"SOME_PRELOAD_LIST":              "x",
		"PERL5LIB":                       "x",
	}
	for k, v := range refused {
		g := localSpec()
		g.Env[k] = v
		err := l.Check(g)
		if err == nil || !strings.Contains(err.Error(), "env "+k+": a role on the scheduler's machine may not set") {
			t.Errorf("env %s=%s: %v", k, v, err)
		}
		if why := localSpecRefusal(g.Args, g.Env, st.Root()); why == "" {
			t.Errorf("env %s: no plan refusal", k)
		}
	}
	paths := map[string][2]string{
		"dotdot env":  {"env", "{engine_dir}/../zz-any/hook.so"},
		"dotdot arg":  {"arg", "--lib={engine_dir}/x/../../zz-any"},
		"store env":   {"env", filepath.Join(st.Root(), "toy", "l1", "zz-any", "hook.so")},
		"store arg":   {"arg", filepath.ToSlash(st.Root()) + "/toy/l2/x"},
		"backslashes": {"env", `{engine_dir}\..\zz-any`},
	}
	for name, c := range paths {
		g := localSpec()
		if c[0] == "env" {
			g.Env["SOME_FILE"] = c[1]
		} else {
			g.Args = append(g.Args, c[1])
		}
		if err := l.Check(g); err == nil || !(strings.Contains(err.Error(), "may not leave the build's folder") || strings.Contains(err.Error(), "names a path in the engine store")) {
			t.Errorf("%s %q: %v", name, c[1], err)
		}
	}
	// (device-visibility names with a value are refused since S4:
	// TestLocalEnv_DeviceVisibilityRefused)
	for _, k := range []string{"CUDA_DEVICE_ORDER", "API_KEY", "PEER_KEYS", "FAKEMODEL_MODELS", "OMP_NUM_THREADS", "GGML_SCHED_MAX_COPIES"} {
		g := localSpec()
		g.Env[k] = "{engine_dir}/model.bin"
		if err := l.Check(g); err != nil {
			t.Errorf("env %s refused: %v", k, err)
		}
	}
}

// The plan check refuses it too: a plan with LD_PRELOAD on its local role
// is rejected with the reason, before anything starts.
func TestLocalRole_LoaderEnvRefusedAtPlan(t *testing.T) {
	h := localHarness(t, 20000)
	h.scripted("s", strings.Replace(serverShaped("a", 1000), `"--api-key-file", KEYFILE],`, `"--api-key-file", KEYFILE], env = {"LD_PRELOAD": "x.so"},`, 1))
	r := h.scriptReport("s")
	if r.Action != PlanReject || !strings.Contains(r.Reason, "env LD_PRELOAD: a role on the scheduler's machine may not set LD_*") {
		t.Fatalf("%s %q", r.Action, r.Reason)
	}
}

// A role on the scheduler's machine without ram_mib is refused: the
// machine's budget counts a role by it, and 0 would count as nothing
// (R4 pre-review, should-fix).
func TestLocalRole_NoRAMFigureRefused(t *testing.T) {
	h := localHarness(t, 20000)
	h.scripted("s", serverShaped("a", 0))
	r := h.scriptReport("s")
	if r.Action != PlanReject || !strings.Contains(r.Reason, "a role there must state its memory (needs.ram_mib above 0)") {
		t.Fatalf("%s %q", r.Action, r.Reason)
	}
}

// panicLauncher panics in Start, as a bug below StartGeneric would.
type panicLauncher struct{ instance.Launcher }

func (panicLauncher) Start(instance.StartSpec) (instance.Child, error) { panic("launcher bug") }

// StartGeneric leaves no key file behind when its context is already done,
// nor when something below it panics (R4 pre-review, nice-to-have).
func TestLocalLaunch_NoKeyFileLeftOnCancelOrPanic(t *testing.T) {
	l := newLocalLaunch(t, localStore(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.StartGeneric(ctx, GenericLaunchSpec{IID: 21, Profile: "p", Role: "host", Local: true, Spec: localSpec()}); err == nil {
		t.Fatal("started with a done context")
	}
	l.Launcher = panicLauncher{}
	func() {
		defer func() { recover() }()
		l.StartGeneric(context.Background(), GenericLaunchSpec{IID: 22, Profile: "p", Role: "host", Local: true, Spec: localSpec()})
	}()
	if ents, _ := os.ReadDir(l.KeyDir); len(ents) != 0 {
		t.Fatalf("key folder has %d files", len(ents))
	}
}

// The plan report of a script whose serving role is on the scheduler's
// machine says it as a kind llama host: server plan does, and as the
// instance's own status does (memberRoles): host "server", no host node,
// only the workers in the placement. The machine is not a registered node.
// The script view still lists the role there, with the machine's budget.
func TestLocalRole_PlanReportLikeHostServer(t *testing.T) {
	h := localHarness(t, 20000)
	h.scripted("s", serverShaped("a", 1000))
	r := h.scriptReport("s")
	if r.Action != PlanStart || r.Host != "server" || r.HostNode != "" {
		t.Fatalf("%s host %q node %q: %s", r.Action, r.Host, r.HostNode, r.Reason)
	}
	if len(r.Placement) != 1 || r.Placement[0].ID != "a" || r.Placement[0].Role != RoleHelper {
		t.Fatalf("placement %+v", r.Placement)
	}
	if r.Script == nil || len(r.Script.Roles) != 2 || r.HostRoom == nil {
		t.Fatalf("script view %+v room %+v", r.Script, r.HostRoom)
	}
	h.localUp("s", "a")
	for _, st := range h.c.statusDoc().Instances {
		if st.Profile == "s" && (st.Host != HostServer || st.HostNode != "") {
			t.Fatalf("status host %q node %q", st.Host, st.HostNode)
		}
	}
}
