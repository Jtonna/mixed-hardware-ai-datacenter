package launch

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The load progress lines a model server may print. They only decide the
// exit word of a launch that ends before it was ready (decideExit).
var (
	fileLoadRE     = regexp.MustCompile(`\[file_load\][^\n]*?\bbytes=(\d+)[^\n]*?\btotal=(\d+)`)
	loadFractionRE = regexp.MustCompile(`load_progress: fraction=([0-9]*\.?[0-9]+)`)
)

// logScan is what the agent keeps of a launch log, line by line.
type logScan struct {
	bytesLoaded int64
	fraction    float64
	tail        []string // last tailLines lines
}

const tailLines = 40

func (s *logScan) line(l string) {
	l = strings.TrimRight(l, "\r")
	s.tail = append(s.tail, l)
	if len(s.tail) > tailLines {
		s.tail = s.tail[len(s.tail)-tailLines:]
	}
	if m := fileLoadRE.FindStringSubmatch(l); m != nil {
		b, err1 := strconv.ParseInt(m[1], 10, 64)
		_, err2 := strconv.ParseInt(m[2], 10, 64)
		if err1 == nil && err2 == nil {
			s.bytesLoaded = b
		}
	}
	if m := loadFractionRE.FindStringSubmatch(l); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			s.fraction = v
		}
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

// began says whether the log showed the model load under way.
func (s *logScan) began() bool { return s.bytesLoaded > 0 || s.fraction > 0 }

// decideExit applies the exit reason order of contract 6.3. A kill for memory
// is known from the runner (exit.OOM) or the kernel log (oomKilled, asked only
// when the order reaches it), never from the program's output. Before ready
// the runner's word needs no signal: the kernel can kill a child of the
// program, which then exits with a code of its own. After ready such a kill
// can be long past, so the exit must be by a signal.
func decideExit(cause, causeMsg string, everReady, loadBegan bool, exit runner.Exit, oomKilled func() bool) (string, string) {
	if cause != "" {
		return cause, causeMsg
	}
	if exit.OOM && (exit.Signal != "" || !everReady) || exit.Signal != "" && oomKilled != nil && oomKilled() {
		return agentproto.ExitOOMKill, ""
	}
	if !everReady && !loadBegan {
		return agentproto.ExitStartFailed, ""
	}
	return agentproto.ExitCrashed, ""
}
