//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// Several fake nodes fetch a program and start it at the same time in one
// process. A child forked for one node must not hold another node's program
// open for writing: its start would fail with "text file busy".
func TestFetchedProgramsStartWhileOthersAreWritten(t *testing.T) {
	prog := append([]byte("#!/bin/sh\nexit 0\n"), bytes.Repeat([]byte("# padding\n"), 200_000)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifest") {
			json.NewEncoder(w).Encode(agentproto.EngineManifest{Engine: "toy", Build: "b1", Platforms: map[string]agentproto.EngineFileSet{
				"p": {Files: []agentproto.EngineFile{{Path: "toy-server", SHA256: sha(prog), Size: int64(len(prog)), Mode: "0755"}}}}})
			return
		}
		w.Write(prog)
	}))
	defer srv.Close()
	root := t.TempDir()
	var wg sync.WaitGroup
	for node := range 6 {
		wg.Go(func() {
			for i := range 60 {
				dir, err := fetchSet(context.Background(), srv.URL, filepath.Join(root, fmt.Sprintf("%d-%d", node, i)), "toy", "b1", "p")
				if err != nil {
					t.Error(err)
					return
				}
				if err := exec.Command(filepath.Join(dir, "toy-server")).Run(); err != nil {
					t.Errorf("node %d, start %d: %v", node, i, err)
				}
			}
		})
	}
	wg.Wait()
}
