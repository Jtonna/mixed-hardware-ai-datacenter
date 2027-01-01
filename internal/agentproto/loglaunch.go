package agentproto

// ValidLogLaunchID reports whether v may be the launch_id of a log push with
// source=launch (agent contract 11.3): 1 to 128 letters, digits, dots,
// dashes, underscores or colons.
func ValidLogLaunchID(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_', c == ':':
		default:
			return false
		}
	}
	return true
}
