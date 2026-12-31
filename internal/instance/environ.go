package instance

import "strings"

// scrubEnv removes every LLAMA_ARG_* variable (design 6: children are started
// without them, because they would silently override the command line).
func scrubEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if len(k) >= len("LLAMA_ARG_") && strings.EqualFold(k[:len("LLAMA_ARG_")], "LLAMA_ARG_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// overrideEnv returns env with every entry of set applied: a variable already
// present under the same name (any case, as on Windows) is dropped first.
func overrideEnv(env, set []string) []string {
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, s := range set {
			sk, _, _ := strings.Cut(s, "=")
			if strings.EqualFold(k, sk) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}
