package api

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// BenchmarkEnginesList is one GET /api/engines over a store of 20 builds
// of 500 files each (the digests and labels of every build are shown).
func BenchmarkEnginesList(b *testing.B) {
	d := enginestore.Open(b.TempDir())
	for i := 0; i < 20; i++ {
		dir := b.TempDir()
		var files []any
		for j := 0; j < 500; j++ {
			name := fmt.Sprintf("lib/f%03d.so", j)
			body := []byte(fmt.Sprintf("build %d file %d", i, j))
			p := filepath.Join(dir, "linux-x86_64-cuda", filepath.FromSlash(name))
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, body, 0o644)
			files = append(files, map[string]any{"path": name, "sha256": engineSum(body), "size": len(body)})
		}
		m := fmt.Sprintf(`{"schema":1,"engine":"alpha","build":"b%02d","runtime":"program","platforms":{"linux-x86_64-cuda":{"files":%s}}}`, i, engToJSON(files))
		os.WriteFile(filepath.Join(dir, "engine.json"), []byte(m), 0o644)
		if _, err := d.Import(dir); err != nil {
			b.Fatal(err)
		}
	}
	s := &Server{opts: Options{Engines: d}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		s.handleEngines(w, httptest.NewRequest("GET", "/api/engines", nil))
		if w.Code != 200 {
			b.Fatal(w.Code)
		}
	}
}
