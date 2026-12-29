package script

import "testing"

// A NUL byte in an argument or an environment value is a plan error with
// the place named (hardening nit): a program's command line and
// environment cannot carry one, and the launch would fail later instead.
func TestRoleValidation_NULByte(t *testing.T) {
	for _, c := range []struct{ body, sub string }{
		{`role("n1", engine("llama"), program = "server", args = ["--x", "a\x00b"])`, "role main: args[1] holds a NUL byte"},
		{`role("n1", engine("llama"), program = "server", env = {"A": "x\x00"})`, `role main: env["A"] holds a NUL byte`},
		{`probe(engine("llama"), "tool", args = ["\x00"])`, "probe: args[0] holds a NUL byte"},
	} {
		_, err := runScript(t, newHost(), "def plan(req, fleet):\n    "+c.body+"\n")
		wantErr(t, err, KindInvalid, c.sub)
	}
}
