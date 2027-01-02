package agentdeploy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The firewall step of potluck-agent-setup and potluck-agent-uninstall, run
// through the scripts' test hooks (POTLUCK_AGENT_TEST_PATH, _ETC, _ONLY) with
// a fake ufw and firewall-cmd first, and only, on PATH.

var fwFakes = map[string]string{
	"ufw": `printf '%s\n' "$*" >> "$FAKE_DIR/ufw.log"
if [ "$1" = delete ] && [ -f "$POTLUCK_AGENT_TEST_ETC/firewall-rules" ]; then
	printf '%s\n' "$*" >> "$FAKE_DIR/deleted-while-listed.log"
fi
if [ "$1" = status ]; then
	s="Status: inactive"; [ -f "$FAKE_DIR/ufw.status" ] && IFS= read -r s < "$FAKE_DIR/ufw.status"
	echo "$s"
	exit 0
fi
# The rules are kept in ufw.rules, in the form "ufw show added" prints them.
# As in ufw, a rule is its source and port: an allow replaces the action and
# the comment of the one there, and a delete ignores the comment.
rules="$FAKE_DIR/ufw.rules"
if [ "$1 $2" = "show added" ]; then
	echo "Added user rules (see 'ufw status' for running firewall):"
	if [ -f "$rules" ]; then
		while IFS= read -r l; do printf '%s\n' "$l"; done < "$rules"
	fi
	exit 0
fi
# ufw.refuse names a port whose allow fails.
if [ "$1" = allow ] && [ -f "$FAKE_DIR/ufw.refuse" ]; then
	IFS= read -r refused < "$FAKE_DIR/ufw.refuse"
	[ "$9" != "$refused" ] || exit 1
fi
op=$1
[ "$op" = delete ] && shift
[ "$1" = allow ] || exit 0
src=${5%/32} port=$9 comment=""
[ "${10}" = comment ] && comment=" comment '${11}'"
key="from $src to any port $port proto tcp"
new="ufw allow $key$comment"
NL='
'
kept="" found=""
if [ -f "$rules" ]; then
	while IFS= read -r l; do
		case $l in
			*" $key"|*" $key comment "*)
			# as in ufw, "delete allow" does not remove a deny
			case $op$l in
				"deleteufw allow "*) ;;
				delete*) kept="$kept$l$NL"; continue ;;
			esac
				found=1
				[ "$op" = delete ] || kept="$kept$new$NL" ;;
			*) kept="$kept$l$NL" ;;
		esac
	done < "$rules"
fi
[ "$op" = delete ] || [ -n "$found" ] || kept="$kept$new$NL"
printf '%s' "$kept" > "$rules"
exit 0
`,
	"firewall-cmd": `printf '%s\n' "$*" >> "$FAKE_DIR/firewall-cmd.log"
if [ -f "$FAKE_DIR/firewalld.running" ]; then echo running; exit 0; fi
echo "not running"; exit 252
`,
}

type fwEnv struct {
	t                  *testing.T
	sh, bin, fake, etc string
	out                string
}

func newFw(t *testing.T, tools ...string) *fwEnv {
	sh := findSh()
	if sh == "" {
		t.Skip("no POSIX sh on this machine")
	}
	dir := t.TempDir()
	f := &fwEnv{t: t, sh: sh, bin: filepath.Join(dir, "bin"), fake: filepath.Join(dir, "fake"), etc: filepath.Join(dir, "etc")}
	for _, d := range []string{f.bin, f.fake} {
		os.MkdirAll(d, 0o755)
	}
	for _, name := range tools {
		os.WriteFile(filepath.Join(f.bin, name), []byte("#!/bin/sh\n"+fwFakes[name]), 0o755)
	}
	for _, name := range []string{"mkdir", "rm"} {
		p := realTool(sh, name)
		if p == "" {
			t.Skipf("no %s next to the sh", name)
		}
		os.WriteFile(filepath.Join(f.bin, name), []byte("#!/bin/sh\nexec '"+shPath(p)+"' \"$@\"\n"), 0o755)
	}
	return f
}

func (f *fwEnv) set(name, body string) {
	os.WriteFile(filepath.Join(f.fake, name), []byte(body), 0o644)
}

func (f *fwEnv) lines(name string) []string {
	b, _ := os.ReadFile(filepath.Join(f.fake, name))
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" && l != "status" && l != "show added" {
			out = append(out, l)
		}
	}
	return out
}

func (f *fwEnv) run(script string, args ...string) {
	f.t.Helper()
	abs, _ := filepath.Abs(script)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.sh, append([]string{shPath(abs)}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "POTLUCK_") && !strings.HasPrefix(strings.ToUpper(kv), "FAKE_DIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "POTLUCK_AGENT_TEST_PATH="+shPath(f.bin), "POTLUCK_AGENT_TEST_ETC="+shPath(f.etc),
		"POTLUCK_AGENT_TEST_ONLY=firewall", "FAKE_DIR="+shPath(f.fake))
	out, err := cmd.CombinedOutput()
	f.out = string(out)
	if err != nil {
		f.t.Fatalf("%s %v: %v\n%s", script, args, err, f.out)
	}
}

// fwPorts are the ports the setup opens: the agent API and the engine ports.
var fwPorts = []string{"50060", "50100:50199"}

func allow(src string) []string {
	var out []string
	for _, port := range fwPorts {
		out = append(out, "allow proto tcp from "+src+" to any port "+port+" comment potluck-agent")
	}
	return out
}

func remove(src string, ports ...string) []string {
	if len(ports) == 0 {
		ports = fwPorts
	}
	var out []string
	for _, port := range ports {
		out = append(out, "delete allow proto tcp from "+src+" to any port "+port)
	}
	return out
}

func same(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s\n got %q\nwant %q", what, got, want)
	}
}

var setupArgs = []string{"--bare", "--potluck", "192.0.2.1:3122", "--model-source", "push"}

// With ufw active the setup allows TCP from Potluck, and from every
// --allow-from network, to the agent and engine ports; the uninstall
// removes exactly those rules.
func TestSetupOpensUfwAndUninstallClosesIt(t *testing.T) {
	f := newFw(t, "ufw", "firewall-cmd")
	f.set("ufw.status", "Status: active\n")
	f.run("potluck-agent-setup", append(setupArgs, "--allow-from", "192.0.2.128/25")...)
	same(t, "ufw calls of the setup", f.lines("ufw.log"), append(allow("192.0.2.1"), allow("192.0.2.128/25")...))
	if len(f.lines("firewall-cmd.log")) != 0 {
		t.Fatalf("firewalld was asked although ufw is active: %v", f.lines("firewall-cmd.log"))
	}
	// Running the setup again adds the same rules (ufw skips the ones it has)
	// and removes none.
	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-setup", append(setupArgs, "--allow-from", "192.0.2.128/25")...)
	same(t, "ufw calls of the second setup", f.lines("ufw.log"), append(allow("192.0.2.1"), allow("192.0.2.128/25")...))

	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), append(remove("192.0.2.1"), remove("192.0.2.128/25")...))
	// A second uninstall has nothing left to remove.
	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the second uninstall", f.lines("ufw.log"), nil)
}

// A setup for another Potluck address removes the rules of the old one.
func TestSetupReplacesTheRulesOfAnOlderSetup(t *testing.T) {
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.run("potluck-agent-setup", setupArgs...)
	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-setup", "--bare", "--potluck", "192.0.2.2:3122", "--model-source", "push")
	same(t, "ufw calls", f.lines("ufw.log"), append(allow("192.0.2.2"), remove("192.0.2.1")...))
}

func TestSetupLeavesAnInactiveUfwAlone(t *testing.T) {
	f := newFw(t, "ufw")
	f.run("potluck-agent-setup", setupArgs...)
	same(t, "ufw calls", f.lines("ufw.log"), nil)
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), nil)
}

func TestSetupNoFirewallFlag(t *testing.T) {
	f := newFw(t, "ufw", "firewall-cmd")
	f.set("ufw.status", "Status: active\n")
	f.set("firewalld.running", "")
	f.run("potluck-agent-setup", append(setupArgs, "--no-firewall")...)
	if b, err := os.ReadFile(filepath.Join(f.fake, "ufw.log")); err == nil {
		t.Fatalf("ufw was called with --no-firewall: %s", b)
	}
	if len(f.lines("firewall-cmd.log")) != 0 {
		t.Fatal("firewall-cmd was called with --no-firewall")
	}
}

// firewalld is not changed: the setup says what to allow.
func TestSetupPrintsAnInstructionForFirewalld(t *testing.T) {
	f := newFw(t, "firewall-cmd")
	f.set("firewalld.running", "")
	f.run("potluck-agent-setup", setupArgs...)
	for _, want := range []string{"firewalld is active", "192.0.2.1", "port port=50060 ", "port port=50100-50199 "} {
		if !strings.Contains(f.out, want) {
			t.Fatalf("the instruction does not say %q:\n%s", want, f.out)
		}
	}
	same(t, "firewall-cmd calls", f.lines("firewall-cmd.log"), []string{"--state"})
}

func (f *fwEnv) record(body string) {
	os.MkdirAll(f.etc, 0o755)
	os.WriteFile(filepath.Join(f.etc, "firewall-rules"), []byte(body), 0o644)
}

const olderRecord = "192.0.2.1 50060\n192.0.2.1 50052\n192.0.2.1 50061\n"

// The uninstall removes the 50052 and 50061 rules an older setup listed.
func TestUninstallRemovesTheRulesOfAnOlderSetup(t *testing.T) {
	f := newFw(t, "ufw")
	f.record(olderRecord)
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), remove("192.0.2.1", "50060", "50052", "50061"))
}

// A new setup on top of an older one removes no 50052 or 50061 rule, not even
// for another Potluck address; it keeps them listed, so that the uninstall
// still removes them.
func TestSetupKeepsTheOlderPortRules(t *testing.T) {
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.record(olderRecord)
	f.run("potluck-agent-setup", "--bare", "--potluck", "192.0.2.2:3122", "--model-source", "push")
	same(t, "ufw calls of the setup", f.lines("ufw.log"), append(allow("192.0.2.2"), remove("192.0.2.1", "50060")...))
	b, _ := os.ReadFile(filepath.Join(f.etc, "firewall-rules"))
	want := "192.0.2.2 50060\n192.0.2.2 50100:50199\n192.0.2.1 50052\n192.0.2.1 50061\n"
	if string(b) != want {
		t.Fatalf("rule list %q, want %q", b, want)
	}

	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), append(remove("192.0.2.2"), remove("192.0.2.1", "50052", "50061")...))
}

// The port range rule is removed while the list is still there, then the list.
func TestUninstallRemovesTheRangeThenTheList(t *testing.T) {
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.run("potluck-agent-setup", setupArgs...)
	f.run("potluck-agent-uninstall")
	same(t, "rules removed while listed", f.lines("deleted-while-listed.log"), remove("192.0.2.1"))
	if _, err := os.Stat(filepath.Join(f.etc, "firewall-rules")); !os.IsNotExist(err) {
		t.Fatalf("the rule list is still there: %v", err)
	}
}

// A rule made by hand for a source and port the setup would open is left as it
// is, not listed, and still there after the uninstall.
func TestSetupLeavesAHandMadeRuleAlone(t *testing.T) {
	for _, hand := range []string{
		"ufw allow from 192.0.2.1 to any port 50100:50199 proto tcp",
		"ufw allow from 192.0.2.1 to any port 50100:50199 proto tcp comment 'opened by hand'",
		"ufw allow log from 192.0.2.1 to any port 50100:50199 proto tcp",
		"ufw deny from 192.0.2.1 to any port 50100:50199 proto tcp",
	} {
		f := newFw(t, "ufw")
		f.set("ufw.status", "Status: active\n")
		f.set("ufw.rules", hand+"\n")
		// /32 is one way to write a single host; ufw shows it without.
		f.run("potluck-agent-setup", append(setupArgs, "--allow-from", "192.0.2.1/32")...)
		same(t, hand+": ufw calls of the setup", f.lines("ufw.log"), append(allow("192.0.2.1")[:1], allow("192.0.2.1/32")[:1]...))
		if !strings.Contains(f.out, "existing ufw rule") {
			t.Fatalf("%s: the setup does not say it left the rule:\n%s", hand, f.out)
		}
		f.run("potluck-agent-uninstall")
		same(t, hand+": rules after the uninstall", f.lines("ufw.rules"), []string{hand})
	}
}

// A later setup without the --allow-from address of a hand-made rule does not
// remove that rule.
func TestSetupAgainKeepsAHandMadeRule(t *testing.T) {
	const hand = "ufw allow from 192.0.2.5 to any port 50100:50199 proto tcp"
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.set("ufw.rules", hand+"\n")
	f.run("potluck-agent-setup", append(setupArgs, "--allow-from", "192.0.2.5")...)
	f.run("potluck-agent-setup", setupArgs...)
	f.run("potluck-agent-uninstall")
	same(t, "rules after the uninstall", f.lines("ufw.rules"), []string{hand})
}

// A port word is a number or first:last; nothing else reaches ufw.
func TestOddPortWordsAreRefused(t *testing.T) {
	const odd = "192.0.2.1 50100:\n192.0.2.1 :50199\n192.0.2.1 1:2:3\n192.0.2.1 50100-50199\n192.0.2.1 any\n"
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.record(odd)
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), nil)

	f.record(odd)
	f.run("potluck-agent-setup", setupArgs...)
	same(t, "ufw calls of the setup", f.lines("ufw.log"), allow("192.0.2.1"))
}

// A rule that carries the setup's comment but is not in the list (the list was
// lost) is taken over: not doubled, listed again, and removed by the uninstall.
func TestSetupTakesOverItsOwnUnlistedRule(t *testing.T) {
	const marked = "ufw allow from 192.0.2.1 to any port 50060 proto tcp comment 'potluck-agent'"
	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.set("ufw.rules", marked+"\n")
	f.run("potluck-agent-setup", setupArgs...)
	same(t, "ufw calls of the setup", f.lines("ufw.log"), allow("192.0.2.1"))
	same(t, "rules after the setup", f.lines("ufw.rules"), []string{marked,
		"ufw allow from 192.0.2.1 to any port 50100:50199 proto tcp comment 'potluck-agent'"})
	b, _ := os.ReadFile(filepath.Join(f.etc, "firewall-rules"))
	if want := "192.0.2.1 50060\n192.0.2.1 50100:50199\n"; string(b) != want {
		t.Fatalf("rule list %q, want %q", b, want)
	}
	os.Remove(filepath.Join(f.fake, "ufw.log"))
	f.run("potluck-agent-uninstall")
	same(t, "ufw calls of the uninstall", f.lines("ufw.log"), remove("192.0.2.1"))
	same(t, "rules after the uninstall", f.lines("ufw.rules"), nil)
}

// The last line says that rules were left only when a deny, reject or limit
// rule was.
func TestSetupLastLineSaysRulesWereLeft(t *testing.T) {
	const left = "; rules that were there before are left as they are (see the warnings above)"
	for _, action := range []string{"allow", "deny", "reject", "limit"} {
		f := newFw(t, "ufw")
		f.set("ufw.status", "Status: active\n")
		f.set("ufw.rules", "ufw "+action+" from 192.0.2.1 to any port 50060 proto tcp\n")
		f.run("potluck-agent-setup", setupArgs...)
		// the hand-made 50060 rule is left: only the range gets an allow
		same(t, action+": ufw calls of the setup", f.lines("ufw.log"), allow("192.0.2.1")[1:])
		var last string
		for _, l := range strings.Split(f.out, "\n") {
			if strings.Contains(l, "ufw is active:") {
				last = strings.TrimRight(l, "\r")
			}
		}
		if last == "" || strings.HasSuffix(last, left) != (action != "allow") {
			t.Fatalf("%s: last line %q\n%s", action, last, f.out)
		}
	}
}

// A new setup run keeps a listed rule that ufw refuses to add again: it is not
// removed and stays listed. A refused rule that was never listed is not listed.
func TestSetupKeepsAListedRuleThatUfwRefuses(t *testing.T) {
	for _, port := range fwPorts {
		f := newFw(t, "ufw")
		f.set("ufw.status", "Status: active\n")
		list := func() string {
			b, _ := os.ReadFile(filepath.Join(f.etc, "firewall-rules"))
			return string(b)
		}
		f.run("potluck-agent-setup", setupArgs...)
		rules, listed := f.lines("ufw.rules"), list()

		f.set("ufw.refuse", port+"\n")
		os.Remove(filepath.Join(f.fake, "ufw.log"))
		f.run("potluck-agent-setup", setupArgs...)
		same(t, port+": ufw calls of the second setup", f.lines("ufw.log"), allow("192.0.2.1"))
		same(t, port+": rules", f.lines("ufw.rules"), rules)
		if got := list(); got != listed {
			t.Fatalf("%s: rule list %q, want %q", port, got, listed)
		}
		if !strings.Contains(f.out, "port "+port+" again; the rule of the earlier setup is kept") {
			t.Fatalf("%s: the setup does not say it kept the rule:\n%s", port, f.out)
		}
		os.Remove(filepath.Join(f.fake, "ufw.log"))
		f.run("potluck-agent-uninstall")
		same(t, port+": ufw calls of the uninstall", f.lines("ufw.log"), remove("192.0.2.1"))
	}

	f := newFw(t, "ufw")
	f.set("ufw.status", "Status: active\n")
	f.set("ufw.refuse", "50060\n")
	f.run("potluck-agent-setup", setupArgs...)
	b, _ := os.ReadFile(filepath.Join(f.etc, "firewall-rules"))
	if want := "192.0.2.1 50100:50199\n"; string(b) != want {
		t.Fatalf("rule list %q, want %q", b, want)
	}
	if !strings.Contains(f.out, "no ufw rule for 192.0.2.1 port 50060") {
		t.Fatalf("the setup does not say the rule is missing:\n%s", f.out)
	}
}

// A listed rule that somebody has since made a deny, reject or limit stays
// that way, with or without the comment: it is not allowed again, stays listed,
// and the setup says so.
func TestSetupKeepsAListedRuleThatIsNoLongerAnAllow(t *testing.T) {
	for _, action := range []string{"deny", "reject", "limit"} {
		for _, comment := range []string{"", " comment 'potluck-agent'"} {
			name := action + comment
			f := newFw(t, "ufw")
			f.set("ufw.status", "Status: active\n")
			list := func() string {
				b, _ := os.ReadFile(filepath.Join(f.etc, "firewall-rules"))
				return string(b)
			}
			f.run("potluck-agent-setup", setupArgs...)
			listed := list()
			changed := "ufw " + action + " from 192.0.2.1 to any port 50060 proto tcp" + comment
			rules := []string{changed, f.lines("ufw.rules")[1]}
			f.set("ufw.rules", strings.Join(rules, "\n")+"\n")

			os.Remove(filepath.Join(f.fake, "ufw.log"))
			f.run("potluck-agent-setup", setupArgs...)
			same(t, name+": ufw calls of the second setup", f.lines("ufw.log"), allow("192.0.2.1")[1:])
			same(t, name+": rules", f.lines("ufw.rules"), rules)
			if got := list(); got != listed {
				t.Fatalf("%s: rule list %q, want %q", name, got, listed)
			}
			for _, want := range []string{"port 50060 is now " + action, "rules that were there before are left as they are"} {
				if !strings.Contains(f.out, want) {
					t.Fatalf("%s: the setup does not say %q:\n%s", name, want, f.out)
				}
			}
			f.run("potluck-agent-uninstall")
			same(t, name+": rules after the uninstall", f.lines("ufw.rules"), []string{changed})
		}
	}
}
