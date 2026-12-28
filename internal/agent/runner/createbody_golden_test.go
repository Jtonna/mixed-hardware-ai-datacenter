package runner

import (
	"encoding/json"
	"testing"
)

// The create body of a container launch in today's mode (the port
// published on an address), byte for byte, as it was before the shared
// network namespace mode existed: a node that does not ask for that mode
// must send Docker exactly this.
const publishBodyGolden = `{"Image":"registry.example/eng/img@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","Cmd":["--port","50100"],"Env":["A=1"],"Labels":{"potluck.launch_unit":"potluck-ln-g1","potluck.node":"02:00:00:00:00:01"},"ExposedPorts":{"50100/tcp":{}},"HostConfig":{"Binds":["/srv/models:/srv/models:ro"],"PortBindings":{"50100/tcp":[{"HostIp":"198.51.100.7","HostPort":"50100"}]},"Memory":6316621824,"MemorySwap":6316621824,"OomScoreAdj":900,"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]]}],"ShmSize":1073741824,"Init":true,"AutoRemove":false}}`

func publishSpec() ContainerSpec {
	return ContainerSpec{Name: "potluck-ln-g1", Image: digestImg, Cmd: []string{"--port", "50100"},
		Env: []string{"A=1"}, Labels: map[string]string{LabelUnit: "potluck-ln-g1", LabelNode: "02:00:00:00:00:01"},
		Binds: []Bind{{Source: "/srv/models", Target: "/srv/models"}}, Ports: []int{50100}, BindAddr: "198.51.100.7",
		MemoryBytes: 6024 << 20, GPU: true, ShmBytes: 1 << 30, OOMScoreAdj: 900}
}

func TestCreateBodyPublishGolden(t *testing.T) {
	b, err := json.Marshal(CreateBody(publishSpec()))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != publishBodyGolden {
		t.Fatalf("the publish-mode create body changed:\n got %s\nwant %s", b, publishBodyGolden)
	}
}
