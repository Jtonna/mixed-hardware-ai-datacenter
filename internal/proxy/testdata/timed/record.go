//go:build ignore

// record.go records streamed answers of a real llama-server, with the
// arrival time of every read, for the derived-rates differential
// (derived_test.go). Run it next to a llama-server that it can reach:
//
//	go run record.go -url http://llama:8080 -out streams.json.gz
//
// Each stream is one chat completion with "stream": true. The recorded
// reads are exactly what the network gave (chunk boundaries included), and
// each read's time is in nanoseconds after the request was sent. The
// server's own timings come in its last event; the test reads them as the
// truth the derived rates are compared to.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type read struct {
	AtNS int64  `json:"at_ns"`
	Data string `json:"data"`
}

type stream struct {
	Name   string `json:"name"`
	Prompt int    `json:"prompt_words"`
	Max    int    `json:"max_tokens"`
	Reads  []read `json:"reads"`
}

func main() {
	url := flag.String("url", "http://localhost:8080", "llama-server")
	out := flag.String("out", "streams.json.gz", "output")
	flag.Parse()
	words := strings.Fields(strings.Repeat("the quick brown fox jumps over the lazy dog while a small bird sings in the old oak tree ", 200))
	prompt := func(n int) string { return strings.Join(words[:n], " ") }
	var all []stream
	seq := 0
	type set struct {
		pws, maxes []int
		reps       int
		ask        string
	}
	sets := []set{
		{[]int{5, 60, 400, 1500}, []int{1, 2, 4, 16, 64, 200}, 2, ""},
		// long answers: the model is asked for a story
		{[]int{5, 400, 1500}, []int{128, 256}, 3, " Now write a long story about the fox and the bird, in many paragraphs."},
	}
	for _, st := range sets {
		for _, pw := range st.pws {
			for _, max := range st.maxes {
				seq++
				for rep := 0; rep < st.reps; rep++ { // a repeat reuses the cached prompt
					body, _ := json.Marshal(map[string]any{
						"model": "m", "stream": true, "max_tokens": max, "temperature": 0, "seed": 1,
						"stream_options": map[string]any{"include_usage": true},
						"messages":       []any{map[string]any{"role": "user", "content": fmt.Sprintf("[%d] %s%s", seq, prompt(pw), st.ask)}},
					})
					t0 := time.Now()
					resp, err := http.Post(*url+"/v1/chat/completions", "application/json", bytes.NewReader(body))
					if err != nil {
						panic(err)
					}
					s := stream{Name: fmt.Sprintf("prompt %d words%s, max %d, run %d", pw, map[bool]string{true: ", story"}[st.ask != ""], max, rep+1), Prompt: pw, Max: max}
					buf := make([]byte, 64<<10)
					for {
						n, err := resp.Body.Read(buf)
						if n > 0 {
							s.Reads = append(s.Reads, read{AtNS: time.Since(t0).Nanoseconds(), Data: string(buf[:n])})
						}
						if err == io.EOF {
							break
						}
						if err != nil {
							panic(err)
						}
					}
					resp.Body.Close()
					all = append(all, s)
					fmt.Fprintf(os.Stderr, "%s: %d reads\n", s.Name, len(s.Reads))
				}
			}
		}
	}
	f, err := os.Create(*out)
	if err != nil {
		panic(err)
	}
	zw := gzip.NewWriter(f)
	enc := json.NewEncoder(zw)
	enc.SetIndent("", " ")
	if err := enc.Encode(all); err != nil {
		panic(err)
	}
	zw.Close()
	f.Close()
}
