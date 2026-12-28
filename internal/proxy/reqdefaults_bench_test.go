package proxy

import (
	"strings"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/wiremap"
)

// benchBody is a streamed chat request of about n bytes: one long user
// message with quotes, escapes and unicode in it, as prompts have.
func benchBody(n int) []byte {
	piece := `The \"quick\" brown fox\n jumps over the lazy dog \u00e9\t42, `
	content := strings.Repeat(piece, n/len(piece)+1)[:n]
	content = strings.TrimRight(content, `\u00e9`) // never end inside an escape
	for strings.HasSuffix(content, `\`) {
		content = content[:len(content)-1]
	}
	return []byte(`{"model":"m","stream":true,"temperature":0.7,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"` + content + `"}]}`)
}

// The request rewrites on bodies of 2 KB, 200 KB and 16 MB: the built-in
// live-timings rewrite, the llama library's request defaults (the same
// key), and both allowlisted keys.
func BenchmarkRequestRewrite(b *testing.B) {
	timings, err := wiremap.ParseDefaults(map[string]any{"/timings_per_token": true})
	if err != nil {
		b.Fatal(err)
	}
	both, err := wiremap.ParseDefaults(map[string]any{"/timings_per_token": true, "/stream_options/include_usage": true})
	if err != nil {
		b.Fatal(err)
	}
	for _, size := range []struct {
		name string
		n    int
	}{{"2KB", 2 << 10}, {"200KB", 200 << 10}, {"16MB", 16 << 20}} {
		body := benchBody(size.n)
		for _, c := range []struct {
			name string
			f    func([]byte) ([]byte, bool)
		}{
			{"builtin", addTimingsPerToken},
			{"defaults", timings.Apply},
			{"both", both.Apply},
		} {
			b.Run(size.name+"/"+c.name, func(b *testing.B) {
				if _, ok := c.f(body); !ok {
					b.Fatal("not rewritten")
				}
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				for b.Loop() {
					c.f(body)
				}
			})
		}
	}
}
