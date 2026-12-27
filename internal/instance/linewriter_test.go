package instance

import (
	"fmt"
	"strings"
	"testing"
)

// sampleLoadLog is a copy of the llama load-log test sample
// (internal/engine/llama/loadlog_test.go): any text of many lines.
// Real-format lines at llama.cpp 330f0189 (see loadlog.go for source lines).
const sampleLoadLog = `llama_model_loader: loaded meta data with 35 key-value pairs
load_tensors: offloaded 49/49 layers to GPU
load_tensors:   CPU_Mapped model buffer size =   360.00 MiB
load_tensors:  RPC0[192.0.2.2:50052] model buffer size =  4000.50 MiB
load_tensors:  RPC0[192.0.2.3:50052] model buffer size =  3000.25 MiB
load_tensors:        CUDA0 model buffer size =  1000.00 MiB
llama_context: n_ctx         = 8192
llama_kv_cache:  RPC0[192.0.2.2:50052] KV buffer size =   200.00 MiB
llama_kv_cache:  RPC0[192.0.2.3:50052] KV buffer size =   150.00 MiB
llama_kv_cache:      CUDA0 KV buffer size =    50.00 MiB
llama_kv_cache:      CUDA0 rotation buffer size =     1.00 MiB
llama_context:  CUDA_Host  output buffer size =     0.98 MiB
llama_context: CUDA0 compute buffer size is 266.0000 MiB, matches expectation of 266.0000 MiB
llama_context:      CUDA0 compute buffer size =   266.00 MiB
llama_context:  RPC0[192.0.2.2:50052] compute buffer size =   100.00 MiB
llama_context:  RPC0[192.0.2.3:50052] compute buffer size =    90.00 MiB
llama_context:  CUDA_Host compute buffer size =    20.00 MiB
`

func TestLineWriterSplitsAnywhere(t *testing.T) {
	text := sampleLoadLog
	for chunk := 1; chunk <= 40; chunk += 3 {
		var lines []string
		w := NewLineWriter(func(s string) { lines = append(lines, s) })
		for i := 0; i < len(text); i += chunk {
			end := i + chunk
			if end > len(text) {
				end = len(text)
			}
			w.Write([]byte(text[i:end]))
		}
		w.Close()
		want := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		if strings.Join(lines, "|") != strings.Join(want, "|") {
			t.Fatalf("chunk %d: got %d lines, want %d", chunk, len(lines), len(want))
		}
	}
}

func TestLineWriterCRLFAndPartialTail(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(s string) { lines = append(lines, s) })
	w.Write([]byte("one\r\ntwo\r\nthr"))
	if len(lines) != 2 || lines[0] != "one" || lines[1] != "two" {
		t.Fatalf("lines = %q", lines)
	}
	w.Close()
	if len(lines) != 3 || lines[2] != "thr" {
		t.Fatalf("after close lines = %q", lines)
	}
	w.Close() // idempotent
	if len(lines) != 3 {
		t.Fatalf("double close emitted: %q", lines)
	}
}

func TestLineWriterBoundsLongLines(t *testing.T) {
	var lines []string
	w := NewLineWriter(func(s string) { lines = append(lines, s) })
	w.Write([]byte(strings.Repeat("a", 3*maxLineBytes) + "\nok\n"))
	if len(lines) != 2 || len(lines[0]) > maxLineBytes || lines[1] != "ok" {
		t.Fatalf("got %d lines, first len %d", len(lines), len(lines[0]))
	}
}

// At -lv 4 the child prints far more; one endless line without a newline
// must not grow the buffer, and the ring must stay at its size.
func TestLineWriterBoundedOnHugeLinesAndRingStaysBounded(t *testing.T) {
	var got []string
	w := NewLineWriter(func(s string) { got = append(got, s) })
	chunk := []byte(strings.Repeat("y", 1<<20))
	for i := 0; i < 20; i++ { // 20 MiB, no newline
		w.Write(chunk)
		if cap(w.buf) > 2*maxLineBytes {
			t.Fatalf("buffer grew to %d", cap(w.buf))
		}
	}
	w.Write([]byte("\nnext\n"))
	if len(got) != 2 || len(got[0]) != maxLineBytes || got[1] != "next" {
		t.Fatalf("got %d lines, first len %d", len(got), len(got[0]))
	}
	r := newRing(50)
	for i := 0; i < 100000; i++ {
		r.Add(fmt.Sprintf("print_info: line %d", i))
	}
	if len(r.Lines()) != 50 || r.Last(1)[0] != "print_info: line 99999" {
		t.Fatalf("ring = %d lines", len(r.Lines()))
	}
}
