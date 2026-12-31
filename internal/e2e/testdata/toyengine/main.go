// Command toyengine is the engine program of the multi-role end-to-end tests
// (script_multirole_test.go), run by potluck-fake-agents --run-programs. It
// listens on --listen:--port and answers:
//
//	GET  /health               200
//	POST /exit                 exits with code 3 (a role that dies)
//	GET  /v1/models            a model list
//	POST /v1/chat/completions  an OpenAI chat answer whose content lists each
//	                           --peers address and whether its /v1/models
//	                           answered 200 (with the peer's key from
//	                           PEER_KEYS, comma-separated in --peers order)
//
// With API_KEY set, /v1 routes want "Authorization: Bearer <API_KEY>".
// --start-delay waits that long before listening (a role slow to be ready).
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
	startDelay := flag.Duration("start-delay", 0, "wait this long before listening")
	flag.Parse()
	key := os.Getenv("API_KEY")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	// the keys this program was given, for tests that look for them in a log
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(key + "," + os.Getenv("PEER_KEYS"))) })
	mux.HandleFunc("POST /exit", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("bye\n"))
		go func() { time.Sleep(50 * time.Millisecond); os.Exit(3) }()
	})
	authed := func(w http.ResponseWriter, r *http.Request) bool {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		if authed(w, r) {
			w.Write([]byte(`{"object":"list","data":[{"id":"toy","object":"model"}]}`))
		}
	})
	peerKeys := strings.Split(os.Getenv("PEER_KEYS"), ",")
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if !authed(w, r) {
			return
		}
		var seen []string
		for i, p := range strings.Split(*peers, ",") {
			if p == "" {
				continue
			}
			st := "down"
			c := http.Client{Timeout: 2 * time.Second}
			req, _ := http.NewRequest(http.MethodGet, "http://"+p+"/v1/models", nil)
			if i < len(peerKeys) && peerKeys[i] != "" {
				req.Header.Set("Authorization", "Bearer "+peerKeys[i])
			}
			if resp, err := c.Do(req); err == nil {
				resp.Body.Close()
				switch resp.StatusCode {
				case 200:
					st = "ok"
				case 401:
					st = "unauthorized"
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
	time.Sleep(*startDelay)
	addr := net.JoinHostPort(*listen, *port)
	fmt.Println("toyengine listening on", addr, "peers", *peers)
	if err := http.ListenAndServe(addr, mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
