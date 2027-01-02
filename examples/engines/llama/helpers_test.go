package llama_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/examples/engines/llama/libtest"
)

// libPath is the library under test.
var libPath = filepath.Join("lib", "llama.star")

// ---- Go values as Starlark values and back ----

func toStar(v any) starlark.Value {
	switch x := v.(type) {
	case starlark.Value:
		return x // already a script value (a fleet.place answer)
	case nil:
		return starlark.None
	case bool:
		return starlark.Bool(x)
	case int:
		return starlark.MakeInt(x)
	case int64:
		return starlark.MakeInt64(x)
	case float64:
		return starlark.Float(x)
	case string:
		return starlark.String(x)
	case []string:
		l := make([]starlark.Value, len(x))
		for i, s := range x {
			l[i] = starlark.String(s)
		}
		return starlark.NewList(l)
	case []int:
		l := make([]starlark.Value, len(x))
		for i, n := range x {
			l[i] = starlark.MakeInt(n)
		}
		return starlark.NewList(l)
	case []any:
		l := make([]starlark.Value, len(x))
		for i, e := range x {
			l[i] = toStar(e)
		}
		return starlark.NewList(l)
	case kv:
		d := starlark.NewDict(len(x))
		for _, e := range x {
			_ = d.SetKey(starlark.String(e.k), toStar(e.v))
		}
		return d
	}
	panic(fmt.Sprintf("toStar: %T", v))
}

// kv is an ordered map, so generated literals are stable.
type kv []struct {
	k string
	v any
}

func (m kv) with(k string, v any) kv {
	return append(m, struct {
		k string
		v any
	}{k, v})
}

func fromStar(v starlark.Value) any {
	switch x := v.(type) {
	case starlark.NoneType:
		return nil
	case starlark.Bool:
		return bool(x)
	case starlark.Int:
		n, _ := x.Int64()
		return n
	case starlark.Float:
		return float64(x)
	case starlark.String:
		return string(x)
	case *starlark.List:
		out := make([]any, x.Len())
		for i := range out {
			out[i] = fromStar(x.Index(i))
		}
		return out
	case starlark.Tuple:
		out := make([]any, len(x))
		for i := range out {
			out[i] = fromStar(x[i])
		}
		return out
	}
	panic(fmt.Sprintf("fromStar: %s", v.Type()))
}

// literal writes v as Starlark source.
func literal(v any) string {
	return toStar(v).String()
}

func profDict(p profile) kv {
	return kv{}.with("kind", "llama").with("model", p.Model).with("ctx", p.Ctx).with("parallel", p.Parallel).
		with("kv_quant", p.KVQuant).with("flash_attn", p.FlashAttn).with("extra_args", nonNilS(p.ExtraArgs)).
		with("tensor_split", nonNilI(p.TensorSplit)).with("host_device_first", p.HostDeviceFirst)
}

func clDict(d clSettings) kv {
	return kv{}.with("server_bin", d.ServerBin).with("models_dir", d.ModelsDir).with("local_device", d.LocalDevice).
		with("cache_ram_mib", d.CacheRAMMiB).with("ctx_checkpoints", d.CtxCheckpoints).
		with("checkpoint_near_min_step", d.CheckpointNearMinStep).with("ctx_checkpoints_device", d.CtxCheckpointsDevice).
		with("host_device_first", d.HostDeviceFirst).with("host_no_mmap", d.HostNoMmap).
		with("node_host_cache_ram_mib", d.NodeHostCacheRAMMiB).with("worker_model_dir", d.WorkerModelDir).
		with("count_host_memory", d.CountHostMemory).with("fill_reserve_kib_per_token", d.FillReserveKiBPerToken)
}

func plDict(pl placement) kv {
	nodes := make([]any, len(pl.Nodes))
	for i, n := range pl.Nodes {
		nodes[i] = kv{}.with("id", n.ID).with("addr", n.Addr).with("local", n.Local).
			with("budget_mib", n.BudgetMiB).with("split_mib", n.SplitMiB)
	}
	return kv{}.with("nodes", nodes).with("tensor_split", nonNilI(pl.TensorSplit)).with("host", pl.Host).
		with("host_device_first", pl.HostDeviceFirst).with("host_reserve_mib", pl.HostReserveMiB)
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilI(s []int) []int {
	if s == nil {
		return []int{}
	}
	return s
}

// ---- the library in a bare Starlark thread ----

// dialect is the script runtime's (internal/script runtime.go fileOptions).
var dialect = &syntax.FileOptions{Set: true, While: false, TopLevelControl: true, GlobalReassign: false, Recursion: false}

// loadLib runs the library's top level with the script runtime's
// placeholder names and stand-ins for the built-ins only hosted_roles uses
// (fail is Starlark's own).
func loadLib(t *testing.T) (starlark.StringDict, *starlark.Thread) {
	t.Helper()
	src, err := os.ReadFile(libPath)
	if err != nil {
		t.Fatal(err)
	}
	unused := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
			return nil, fmt.Errorf("%s is not available in the function-level test", name)
		})
	}
	pre := starlark.StringDict{
		"BIND": starlark.String("{bind}"), "PORT": starlark.String("{port}"), "KEYFILE": starlark.String("{keyfile}"),
		"MODELS": starlark.String("{models}"), "KEY": starlark.String("{key}"), "ENGINE_DIR": starlark.String("{engine_dir}"),
		"role": unused("role"), "addr": unused("addr"), "mem": unused("mem"),
		"engine": unused("engine"), "probe": unused("probe"), "plan": unused("plan"), "engine_settings": unused("engine_settings"),
		"files": starlarkstruct.FromStringDict(starlark.String("files"), starlark.StringDict{"path": unused("files.path"), "stat": unused("files.stat")}),
	}
	th := &starlark.Thread{Name: "lib", Print: func(*starlark.Thread, string) {}}
	g, err := starlark.ExecFileOptions(dialect, th, "@llama//llama.star", src, pre)
	if err != nil {
		t.Fatalf("library: %v", err)
	}
	g.Freeze()
	return g, th
}

// call calls a library function with Go arguments and returns its result as Go values.
func call(t *testing.T, g starlark.StringDict, th *starlark.Thread, name string, args ...any) any {
	t.Helper()
	sargs := make(starlark.Tuple, len(args))
	for i, a := range args {
		sargs[i] = toStar(a)
	}
	v, err := libtest.CallStar(th, g, name, sargs)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return fromStar(v)
}
