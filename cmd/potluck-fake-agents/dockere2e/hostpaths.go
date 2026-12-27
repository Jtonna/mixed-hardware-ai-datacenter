//go:build dockerit

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agent/runner"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
)

// The agent itself in a container (release 0.1.13 review, items A and B).
//
// Phase 1: the agent's model folder is a bind mount at another path inside
// its container than on the Docker host. A container launch must be given
// the host-side source (a sibling that really reads a model file through
// it), get the key written into it (not bound from the agent's state dir,
// which is not on the host), and carry this node's label. It then starts a
// launch with a long lease and a decoy container of another node, and
// leaves both running.
//
// Phase 2 (after the caller replaced the agent container, so its state dir
// is gone): the agent's start-up sweep has removed the orphan of phase 1 and
// left the decoy alone. The decoy is removed at the end.

const (
	orphanID = "plk-agentfix-orph"
	decoyCtr = "potluck-plk-agentfix-decoy"
)

func runHostPaths(c *client, reg agentproto.RegisterRequest, image, socket, inner, modelRel, modelContent string, phase int) {
	eng := runner.NewDockerEngine(socket)
	ctx := context.Background()
	if phase == 2 {
		var err error
		for i := 0; i < 40; i++ {
			if _, err = eng.Inspect(ctx, runner.ContainerName(agentproto.LaunchUnitPrefix+orphanID)); errors.Is(err, runner.ErrNoContainer) {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		check(errors.Is(err, runner.ErrNoContainer), "sweep: the orphan engine container of the replaced agent is gone (inspect: %v)", err)
		d, err := eng.Inspect(ctx, decoyCtr)
		check(err == nil && d.Running, "sweep: another node's container is left running (%v)", err)
		st := c.state()
		check(st.State == "" || st.State == agentproto.StateNone || st.LaunchID == "", "sweep: the new agent has no launch (state %q)", st.State)
		eng.Remove(ctx, decoyCtr)
		return
	}

	const key = "hostpath-key-0123456789abcdef"
	// httpd serves the model file's content and the key file's mode, behind
	// basic auth with the key.
	script := `mkdir -p /www; echo "/:plk:$(cat "$1")" > /tmp/h.conf; cat "$3" > /www/model; stat -c '%a %F' "$1" > /www/keyinfo; echo started-hostpath; exec httpd -f -p "$2" -h /www -c /tmp/h.conf`
	req := launchReq("plk-agentfix-hp1", agentproto.GenericSpec{Engine: "tinyc", Build: "b1", Runtime: agentproto.RuntimeContainer, Image: image,
		Args: []string{"sh", "-c", script, "sh", "{keyfile}", "{port}", "{file:" + modelRel + "}"}, ExpectRAMMiB: 50, APIKey: key})
	req.LeaseTTLS = 60
	code, body := c.do("POST", agentproto.PathLaunch, req)
	check(code == 202, "hostpath: POST /launch accepted (HTTP %d %.300s)", code, body)
	if code != 202 {
		return
	}
	st := c.waitState(agentproto.StateReady, 90*time.Second)
	check(st.State == agentproto.StateReady, "hostpath: ready (state %s, exit %+v)", st.State, st.Exit)
	var raw struct {
		HostConfig struct{ Binds []string }
		Config     struct {
			Cmd, Env []string
			Labels   map[string]string
		}
	}
	rb := dockerGet(socket, "/containers/potluck-plk-agentfix-hp1/json")
	json.Unmarshal(rb, &raw)
	bind := ""
	if len(raw.HostConfig.Binds) == 1 {
		bind = raw.HostConfig.Binds[0]
	}
	src := strings.TrimSuffix(bind, ":"+inner+":ro")
	check(len(raw.HostConfig.Binds) == 1 && strings.HasSuffix(bind, ":"+inner+":ro") && src != inner && src != "",
		"hostpath: the model folder %s is bound from its host-side source %q, not from the agent's own path (binds %v)", inner, src, raw.HostConfig.Binds)
	check(!strings.Contains(string(rb), key), "hostpath: the key is not in docker inspect")
	check(strings.Contains(strings.Join(raw.Config.Cmd, " "), "/potluck-launch/key"), "hostpath: {keyfile} is the path inside the container (%v)", raw.Config.Cmd)
	check(raw.Config.Labels[runner.LabelNode] == reg.ID, "hostpath: the container carries this node's label %s=%q", runner.LabelNode, raw.Config.Labels[runner.LabelNode])
	url := fmt.Sprintf("http://%s:%d/", nodeHost, st.Port)
	code, b := httpGet(url+"model", "wrong-key", "plk")
	check(code == 401, "hostpath: wrong key refused (HTTP %d)", code)
	code, b = httpGet(url+"model", key, "plk")
	check(code == 200 && b == modelContent, "hostpath: the engine read the model file through the host-side bind (HTTP %d %q, want %q)", code, b, modelContent)
	code, b = httpGet(url+"keyinfo", key, "plk")
	check(code == 200 && b == "444 regular file", "hostpath: the key is a regular 0444 file in the container, not an empty folder (%q)", b)
	keyNowhere(c, "hostpath", key)
	code, _ = c.do("DELETE", "/launch/plk-agentfix-hp1", nil)
	st = c.waitState(agentproto.StateExited, 30*time.Second)
	check(code == 200 && st.State == agentproto.StateExited, "hostpath: stopped (state %s)", st.State)

	// For phase 2: an engine container left running with a long lease, and
	// a decoy of another node.
	req = launchReq(orphanID, agentproto.GenericSpec{Engine: "tinyc", Build: "b1", Runtime: agentproto.RuntimeContainer, Image: image,
		Args: []string{"sh", "-c", `mkdir -p /www; echo orphan > /www/x; exec httpd -f -p "$1" -h /www`, "sh", "{port}"}, ExpectRAMMiB: 50})
	req.LeaseTTLS = 600
	code, body = c.do("POST", agentproto.PathLaunch, req)
	st = c.waitState(agentproto.StateReady, 90*time.Second)
	check(code == 202 && st.State == agentproto.StateReady, "orphan: launch %s ready, left running for the sweep (HTTP %d %.200s)", orphanID, code, body)
	eng.Remove(ctx, decoyCtr)
	id, err := eng.Create(ctx, runner.ContainerSpec{Name: decoyCtr, Image: image, Cmd: []string{"sleep", "600"},
		Labels:      map[string]string{runner.LabelUnit: agentproto.LaunchUnitPrefix + "plk-agentfix-decoy", runner.LabelNode: "another-node"},
		MemoryBytes: 64 << 20})
	if err == nil {
		err = eng.Start(ctx, id)
	}
	check(err == nil, "orphan: decoy container of another node started (%v)", err)
}
