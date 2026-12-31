package config

import (
	"strings"
	"testing"
)

func TestHostSettings(t *testing.T) {
	c := mustParse(t, "profiles: {}\n")
	if c.Defaults.HostOverheadMiB != 1024 || c.Defaults.HostNoMmap {
		t.Fatalf("%+v", c.Defaults)
	}
	c = mustParse(t, "defaults: {host_overhead_mib: 1500, host_no_mmap: true}\nprofiles: {}\n")
	if c.Defaults.HostOverheadMiB != 1500 || !c.Defaults.HostNoMmap {
		t.Fatalf("%+v", c.Defaults)
	}
	for _, v := range []string{"-1", "16385"} {
		if err := parseErr("defaults: {host_overhead_mib: " + v + "}\nprofiles: {}\n"); err == nil || !strings.Contains(err.Error(), "host_overhead_mib") {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, k := range []string{"host_overhead_mib", "host_no_mmap"} {
		if _, ok := SettingFieldByKey(ScopeSettings, k); !ok {
			t.Errorf("%s is not in the schema", k)
		}
	}
}
