package generic

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ExpandCommand replaces ${PORT} in cmd and splits it into argv using
// shell-like rules, without invoking a shell: whitespace separates words;
// single quotes are literal; inside double quotes a backslash escapes only
// '"', '\' and '$'; outside quotes a backslash escapes the next character.
// No other expansion ($VAR, globs, ~) is performed.
func ExpandCommand(cmd string, port int) ([]string, error) {
	cmd = strings.ReplaceAll(cmd, "${PORT}", strconv.Itoa(port))
	var (
		args    []string
		cur     strings.Builder
		inWord  bool
		quote   byte // 0, '\'' or '"'
		escaped bool
	)
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case escaped:
			cur.WriteByte(c)
			escaped = false
		case quote == '\'':
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case quote == '"':
			switch {
			case c == '"':
				quote = 0
			case c == '\\' && i+1 < len(cmd) && strings.IndexByte("\"\\$", cmd[i+1]) >= 0:
				i++
				cur.WriteByte(cmd[i])
			default:
				cur.WriteByte(c)
			}
		case c == '\\':
			escaped, inWord = true, true
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if escaped {
		return nil, errors.New("instance: command ends with a backslash")
	}
	if quote != 0 {
		return nil, fmt.Errorf("instance: unterminated %c quote in command", quote)
	}
	if inWord {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, errors.New("instance: empty command")
	}
	return args, nil
}
