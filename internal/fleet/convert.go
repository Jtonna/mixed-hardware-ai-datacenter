package fleet

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseTotalUsed parses the output of local_probe_cmd: the first non-empty
// line, "total, used", in MiB.
func ParseTotalUsed(out []byte) (total, used int, err error) {
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) != 2 {
			return 0, 0, fmt.Errorf("probe output %q: want \"total, used\"", line)
		}
		total, err = strconv.Atoi(strings.TrimSpace(parts[0]))
		if err == nil {
			used, err = strconv.Atoi(strings.TrimSpace(parts[1]))
		}
		if err != nil || total < 0 || used < 0 {
			return 0, 0, fmt.Errorf("probe output %q: not two non-negative integers", line)
		}
		return total, used, nil
	}
	return 0, 0, fmt.Errorf("probe output is empty")
}
