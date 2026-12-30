package fitparams

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/harness"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/testutil/llamalib"
)

// Every Parse call of this package's tests is recorded and, after them,
// run through the llama library's fit_parse (TestMain): the port must give
// the same projection or the same error on each.
var parses llamalib.Calls[llamalib.ParseCall]

// leastParses is what the committed tests give: the floor of the check.
const leastParses = 502

func init() {
	recorder = func(stdout string, devices []string, modelBytes int64, p Projection, err error) {
		parses.Add(llamalib.ParseKey(stdout, devices, modelBytes), llamalib.ParseCall{Stdout: stdout, Devices: devices, Bytes: modelBytes, P: p, Err: err})
	}
}

// libraryMatches is the check TestMain runs after the tests: 0 on no
// difference.
func libraryMatches() int {
	l, err := llamalib.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "llama library:", err)
		return 1
	}
	calls := parses.Snapshot()
	var bad []string
	for _, c := range calls {
		if d := l.CheckParse(c); d != "" {
			bad = append(bad, fmt.Sprintf("Parse(%.80q, %q, %d): %s", c.Stdout, c.Devices, c.Bytes, d))
		}
	}
	fmt.Fprintf(os.Stderr, "fit_parse against Parse: %d distinct calls (%d in all), %d differences\n", len(calls), parses.Total, len(bad))
	if len(bad) > 0 {
		if len(bad) > 40 {
			bad = append(bad[:40], fmt.Sprintf("... and %d more", len(bad)-40))
		}
		fmt.Fprintln(os.Stderr, strings.Join(bad, "\n"))
		return 1
	}
	if f := llamalib.Floor("fit_parse", len(calls), leastParses); f != "" {
		fmt.Fprintln(os.Stderr, f)
		return 1
	}
	return 0
}

// The fake tool's printer in both forms over a set of specs, read back with
// Parse (and so checked against the library after the tests).
func TestFakePrinterSweep(t *testing.T) {
	bin := harness.BuildFakeLlama(t)
	specs := []struct {
		spec    string
		devices []string
	}{
		{"RPC0:2684:150:111,RPC1:10000:1051:203;Host:303:0:12", []string{"RPC0", "RPC1"}},
		{"CUDA0:12000:900:400;Host:1000:0:40", []string{"CUDA0"}},
		{"RPC0:6000:100:50,RPC1:6000:100:50,CUDA0:0:20:10;Host:1000:0:5", []string{"RPC0", "RPC1", "CUDA0"}},
		{"RPC0:13000:0:0", []string{"RPC0"}},                   // no Host part
		{"RPC0:x:1:1;Host:0:0:0", []string{"RPC0"}},            // not a number
		{"RPC0:2000000:1:1;Host:0:0:0", []string{"RPC0"}},      // above MaxMiB
		{"CUDA0:7000:100:100;Host:6000:0:0", []string{"RPC0"}}, // another device
		{"CUDA0:7000:100:100;Host:6000:0:0", []string{"CUDA0", "RPC0"}},
	}
	n := 0
	for _, form := range []string{"on", "json"} {
		for _, s := range specs {
			for _, lazy := range []string{"", "300", "999999"} {
				if form == "on" && lazy != "" {
					continue
				}
				argv := []string{bin, "--model", "m.gguf", "--fit", "off", "--device", strings.Join(s.devices, ","), "--fit-print", form}
				env := append(os.Environ(), "FAKELLAMA_FIT_PRINT="+s.spec)
				if lazy != "" {
					env = append(env, "FAKELLAMA_FIT_LAZY="+lazy)
				}
				res, err := Run(context.Background(), argv, env, 0)
				if err != nil {
					t.Fatalf("%s %s: %v", form, s.spec, err)
				}
				for _, mb := range []int64{0, 6000, 13000, 13300, 20000} {
					Parse(res.Stdout, s.devices, mb*mib)
					n++
				}
				Parse("garbage\n"+res.Stdout, s.devices, 13000*mib)
				n++
			}
		}
	}
	if n < 100 {
		t.Fatalf("%d parses", n)
	}
}

// Variants of the JSON and text forms around each rule's edge, read with
// Parse (and so checked against the library after the tests).
func TestParseVariantsSweep(t *testing.T) {
	subs := [][2]string{
		{"", ""},
		{`"flash_attn":"enabled"`, `"flash_attn":"on"`},
		{`"flash_attn":"enabled"`, `"flash_attn":"off"`},
		{`"flash_attn":"enabled"`, `"flash_attn":null`},
		{`"type_k":"q8_0","type_v":"q8_0"`, `"type_k":"f16","type_v":"F16 "`},
		{`"type_k":"q8_0","type_v":"q8_0"`, `"type_k":"bf16","type_v":"q4_0"`},
		{`"type_k":"q8_0","type_v":"q8_0"`, `"type_k":"","type_v":"f32"`},
		{`"n_ctx":131072`, `"n_ctx":-5`},
		{`"n_ctx":131072`, `"n_ctx":131072.0`},
		{`"n_ctx":131072`, `"n_ctx":"x"`},
		{`"output":0,"self":25064}`, `"output":0,"self":25064,"scratch":300}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25064,"scratch":null}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25064,"scratch":-1}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25164,"draft":{"model":60,"context":20,"compute":20,"output":0,"self":100,"scratch":7}}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25064,"draft":{"model":60,"context":20,"compute":20,"output":0,"self":100}}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25164,"draft":{"model":60,"context":20,"compute":20,"output":0,"self":95}}`},
		{`"output":0,"self":25064}`, `"output":0,"self":25164,"draft":{"model":60,"context":20,"compute":20,"self":100}}`},
		{`"output":1,"self":328}`, `"output":1,"self":328,"scratch":44}`},
		{`"output":1,"self":328}`, `"output":1,"self":378,"draft":{"model":20,"context":10,"compute":20,"output":0,"self":50,"scratch":3}}`},
		{`"model":11260`, `"model":11262`},
		{`"model":11260`, `"model":11263`},
		{`"model_resident":273`, `"model_resident":null`},
		{`"model_mapped_lazy":10987`, `"model_mapped_lazy":2000000`},
		{`"name":"Host"`, `"name":"host"`},
		{`"name":"Host",`, ``},
		{`"name":"CUDA0"`, `"name":"  "`},
		{`"name":"CUDA0"`, `"name":"CUDA0[x]"`},
		{`"name":"CUDA0"`, `"name":7`},
		{`"index":0`, `"index":1`},
		{`"index":0`, `"index":null`},
		{`"index":0`, `"index":true`},
		{`"unit":"MiB"`, `"unit":"MB"`},
		{`"unit":"MiB"`, `"unit":null`},
		{`"schema":"potluck-fit/1"`, `"schema":"potluck-fit/2"`},
		{`"schema":"potluck-fit/1",`, ``},
		{`"commit":"602c4ba02"`, `"commit":"602c4b"`},
		{`"commit":"602c4ba02"`, `"commit":"602C4BA02"`},
		{`"commit":"602c4ba02"`, `"commit":"602c4bz02"`},
		{`"build":{"commit":"602c4ba02","number":7001}`, `"build":null`},
		{`"build":{"commit":"602c4ba02","number":7001}`, `"build":"602c4ba02"`},
		{`"devices":[`, `"devices":[null,`},
		{`"devices":[`, `"devices":[7,`},
		{`"compute":572`, `"compute":-1`},
		{`"compute":572`, `"compute":1048577`},
		{`"compute":572`, `"compute":1048576`},
		{`"context":1769`, `"context":1.5`},
		{`"self":25064`, `"self":25070`},
		{`"self":25064`, `"self":25071`},
		{`"unit":"MiB",`, `"unit":"MiB","extra":{"a":[1,2,{"b":null}]},`},
	}
	devices := []string{"CUDA0"}
	n := 0
	for _, s := range subs {
		out := qwen4
		if s[0] != "" {
			if !strings.Contains(out, s[0]) {
				t.Fatalf("no %q in the sample", s[0])
			}
			out = strings.Replace(out, s[0], s[1], 1)
		}
		for _, mb := range []int64{33985, 33985 - 679, 33985 - 680, 33985 + 679 + 8496, 33985 + 680 + 8496} {
			Parse(out, devices, mb*mib)
			n++
		}
	}
	Parse(qwen4+qwen4, devices, qwen4Bytes)
	Parse(`{"schema":`, devices, qwen4Bytes)
	Parse(`  {}  `, devices, qwen4Bytes)
	Parse(`[1]`, devices, qwen4Bytes)
	// the text form around the 128 MiB floor and MaxMiB
	for _, sum := range []int{1000 - 129, 1000 - 128, 1000 + 128 + 250, 1000 + 129 + 250} {
		for _, host := range []string{"Host 0 0 0", "Host 0 0 0\nHost 0 0 0", ""} {
			Parse(fmt.Sprintf("RPC0 %d 10 10\n%s\n", sum, host), []string{"RPC0"}, 1000*mib)
			Parse(fmt.Sprintf("RPC0[1.2.3.4:5] %d 10 10\r\n  %s  ", sum, host), []string{"RPC0"}, 1000*mib)
			n += 2
		}
	}
	for _, line := range []string{"RPC0 +5 0 0", "RPC0 -0 0 0", "RPC0 007 0 0", "RPC0 1048576 0 0", "RPC0 1048577 0 0", "RPC0 99999999999999999999 0 0",
		"RPC0 5 0", "RPC0 5 0 0 0", "RPC0 ٣ 0 0", "RPC0 1_0 0 0", "RPC0 0x10 0 0", "\tRPC0\t5\t0\t0"} {
		Parse(line+"\nHost 995 0 0\n", []string{"RPC0"}, 1000*mib)
		n++
	}
	Parse("RPC0 500 0 0\nHost 500 0 0\n", []string{"RPC0"}, 0)
	Parse("RPC0 500 0 0\nHost 500 0 0\n", []string{"RPC0"}, (1000<<20)-(1<<19))
	Parse("RPC0 500 0 0\nHost 500 0 0\n", []string{"RPC0"}, (1000<<20)-(1<<19)-1)
	if n < 280 {
		t.Fatalf("%d parses", n)
	}
}
