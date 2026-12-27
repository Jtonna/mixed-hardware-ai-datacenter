// Command toyengine is the engine program of the multi-role end-to-end tests
// (script_multirole_test.go), run by potluck-fake-agents --run-programs. It
// listens on --listen:--port and answers:
//
//	GET  /health               200
//	POST /exit                 exits with code 3 (a role that dies)
//	POST /v1/chat/completions  an OpenAI chat answer whose content lists each
//	                           --peers address and whether its /health answered
//
// With API_KEY set, /v1 routes want "Authorization: Bearer <API_KEY>".
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1", "address")
	port := flag.String("port", "0", "port")
	peers := flag.String("peers", "", "comma-separated host:port of the other roles")
	flag.Parse()
	key := os.Getenv("API_KEY")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	mux.HandleFunc("POST /exit", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("bye\n"))
		go func() { time.Sleep(50 * time.Millisecond); os.Exit(3) }()
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var seen []string
		for _, p := range strings.Split(*peers, ",") {
			if p == "" {
				continue
			}
			st := "down"
			c := http.Client{Timeout: 2 * time.Second}
			if resp, err := c.Get("http://" + p + "/health"); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					st = "ok"
				}
			}
			seen = append(seen, p+"="+st)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"object": "chat.completion", "model": "toy",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "peers: " + strings.Join(seen, " ")}}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	})
	addr := net.JoinHostPort(*listen, *port)
	fmt.Println("toyengine listening on", addr, "peers", *peers)
	if err := http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
