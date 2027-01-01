package launch

import (
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// logScan is what the agent keeps of a launch log, line by line.
type logScan struct {
	tail []string // last tailLines lines
}

const tailLines = 40

func (s *logScan) line(l string) {
	l = strings.TrimRight(l, "\r")
	s.tail = append(s.tail, l)
	if len(s.tail) > tailLines {
		s.tail = s.tail[len(s.tail)-tailLines:]
	}
}

// feed consumes a chunk of log bytes; an incomplete last line is kept in
// partial until the rest arrives.
func (s *logScan) feed(partial *[]byte, b []byte) {
	buf := append(*partial, b...)
	for {
		i := indexByte(buf, '\n')
		if i < 0 {
			break
		}
		s.line(string(buf[:i]))
		buf = buf[i+1:]
	}
	// Keep a bounded partial line.
	if len(buf) > 64<<10 {
		s.line(string(buf))
		buf = nil
	}
	*partial = append([]byte(nil), buf...)
}

// flush takes a last line that has no line end (the process is gone; nothing
// more will come).
func (s *logScan) flush(partial *[]byte) {
	if len(*partial) > 0 {
		s.line(string(*partial))
		*partial = nil
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// decideExit applies the exit reason order of contract 6.3. A kill for memory
// is known from the runner (exit.OOM) or the kernel log (oomKilled, asked only
// when the order reaches it), never from the program's output. Before ready
// the runner's word needs no signal: the kernel can kill a child of the
// program, which then exits with a code of its own. After ready such a kill
// can be long past, so the exit must be by a signal.
func decideExit(cause, causeMsg string, everReady bool, exit runner.Exit, oomKilled func() bool) (string, string) {
	if cause != "" {
		return cause, causeMsg
	}
	if exit.OOM && (exit.Signal != "" || !everReady) || exit.Signal != "" && oomKilled != nil && oomKilled() {
		return agentproto.ExitOOMKill, ""
	}
	if !everReady {
		return agentproto.ExitStartFailed, ""
	}
	return agentproto.ExitCrashed, ""
}
