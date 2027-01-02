package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sync"
)

// requestLog wraps next: with FAKEMODEL_REQUEST_LOG set, every POST body is
// appended to that file as one JSON line ({"path", "body"}), byte for byte
// as it arrived, before next reads it.
func requestLog(next http.Handler) http.Handler {
	path := os.Getenv("FAKEMODEL_REQUEST_LOG")
	if path == "" {
		return next
	}
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			line, _ := json.Marshal(map[string]string{"path": r.URL.Path, "body": string(b)})
			mu.Lock()
			if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				f.Write(append(line, '\n'))
				f.Close()
			}
			mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}
