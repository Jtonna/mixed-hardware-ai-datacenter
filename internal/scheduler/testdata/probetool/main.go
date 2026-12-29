// Command probetool is the tool probe_test.go runs through probeHost.Probe.
// The first argument picks what it does; any other first argument (or none)
// prints its arguments, environment and working folder as JSON.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	switch mode {
	case "sleep":
		time.Sleep(time.Minute)
	case "flood":
		line := strings.Repeat("x", 4096) + "\n"
		for {
			if _, err := os.Stdout.WriteString(line); err != nil {
				os.Exit(1)
			}
		}
	case "fail":
		fmt.Fprintln(os.Stderr, "the tool says no")
		os.Exit(3)
	case "failargs": // print the other arguments to stderr, then fail
		fmt.Fprintln(os.Stderr, "the tool says no to", strings.Join(os.Args[2:], " "))
		os.Exit(4)
	default:
		if platformMode(mode, os.Args[2:]) {
			return
		}
		wd, _ := os.Getwd()
		json.NewEncoder(os.Stdout).Encode(map[string]any{"args": os.Args[1:], "env": os.Environ(), "cwd": wd})
	}
}
