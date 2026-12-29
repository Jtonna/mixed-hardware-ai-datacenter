//go:build !windows

package instance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// StartSpec.Environ replaces the inherited environment: the child sees its
// entries, Env and BuildEnv over them, and nothing of the launcher's (a
// script role on the scheduler's machine, R4 pre-review finding 1c).
func TestStartSpecEnvironInheritsNothing(t *testing.T) {
	ports, err := NewPortAllocator(5800, 5810)
	if err != nil {
		t.Fatal(err)
	}
	l := &ProcessLauncher{Ports: ports, Env: []string{"SCHEDULER_SECRET=s3cret", "PATH=" + os.Getenv("PATH")}}
	out := filepath.Join(t.TempDir(), "env")
	ch, err := l.Start(StartSpec{
		Build:    func(int) ([]string, error) { return []string{"/bin/sh", "-c", "env > " + out + "; sleep 30"}, nil },
		Environ:  []string{"PATH=/usr/bin:/bin", "A=base", "B=base"},
		Env:      []string{"B=env"},
		BuildEnv: func(int) ([]string, error) { return []string{"C=build"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Stop(StopKill)
	var got string
	for i := 0; i < 100; i++ {
		b, _ := os.ReadFile(out)
		if got = string(b); strings.Contains(got, "C=build") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Contains(got, "SCHEDULER_SECRET") || !strings.Contains(got, "A=base\n") || !strings.Contains(got, "B=env\n") ||
		!strings.Contains(got, "C=build\n") || !strings.Contains(got, "PATH=/usr/bin:/bin\n") {
		t.Fatalf("child env:\n%s", got)
	}
}
