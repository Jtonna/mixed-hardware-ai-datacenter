// Package llamabuild holds the test of llama-engine-package.sh.
package llamabuild

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func findBash() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return ""
}

func write(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func TestScriptsParse(t *testing.T) {
	b := findBash()
	if b == "" {
		t.Skip("no bash")
	}
	for _, s := range []string{"llama-engine-package.sh", "stage-llama.sh"} {
		// relative, so that the path also suits Git Bash on Windows
		if out, err := exec.Command(b, "-n", s).CombinedOutput(); err != nil {
			t.Errorf("bash -n %s: %v %s", s, err, out)
		}
	}
}
