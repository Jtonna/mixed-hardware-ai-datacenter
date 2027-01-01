package runner

import "strings"

// scrubLlamaArgs removes every LLAMA_ARG_* variable from the agent's own
// environment, compared case-insensitively. The model server would read them
// as arguments and they would override the command line the scheduler built
// (--ctx-checkpoints, --cache-ram and the rest), so the child must not
// inherit them from the agent. A launch's own variables are not cleaned here.
func scrubLlamaArgs(env []string) []string {
	const pre = "LLAMA_ARG_"
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if len(k) >= len(pre) && strings.EqualFold(k[:len(pre)], pre) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
