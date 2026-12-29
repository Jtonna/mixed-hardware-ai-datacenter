package deploy

import (
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// The scheduler's container runs with no-new-privileges (R4 pre-review
// finding 3): nothing in it, script roles included, can gain privileges by
// exec. The other services keep their own options.
func TestComposeSchedulerNoNewPrivileges(t *testing.T) {
	b, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Services map[string]struct {
			SecurityOpt []string `yaml:"security_opt"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	if opt := c.Services["potluck"].SecurityOpt; !slices.Contains(opt, "no-new-privileges:true") {
		t.Fatalf("potluck security_opt %q", opt)
	}
	if opt := c.Services["potluck-share"].SecurityOpt; !slices.Equal(opt, []string{"apparmor=unconfined"}) {
		t.Fatalf("potluck-share security_opt changed: %q", opt)
	}
}
