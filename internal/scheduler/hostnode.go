package scheduler

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/agentproto"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/instance"
)

// newAPIKey is a fresh per-launch key: 32 characters of [A-Za-z0-9_-].
func newAPIKey() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// LaunchRefused is a launch an agent refused (contract 6.2), carried out
// with the agent's reason, so the core can
// tell a refusal that is not the load's fault (reading_devices) from one
// that is. Its text is the error text the callers had before.
type LaunchRefused struct {
	Node            core.NodeID
	Reason, Message string
	Text            string
}

func (e *LaunchRefused) Error() string { return e.Text }

// devicesReadRefusal reports the node of a launch refused reading_devices.
func devicesReadRefusal(err error) (core.NodeID, bool) {
	var lr *LaunchRefused
	if errors.As(err, &lr) && lr.Reason == agentproto.ReasonReadingDevices {
		return lr.Node, true
	}
	return "", false
}

// hostExitInfo is the agent's exit of a serving launch as noteScriptKill
// reads it: the reason word is the first word of st.Reason.
func hostExitInfo(st instance.ExitStatus) *agentproto.ExitInfo {
	reason, msg, _ := strings.Cut(st.Reason, ": ")
	return &agentproto.ExitInfo{Reason: reason, Message: msg}
}

// LeaseNode is one machine of the instance that serves a request, as the
// request log keeps it.
type LeaseNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`           // hostname when known, else the id
	Role string `json:"role"`           // host (it serves) or helper
	Addr string `json:"addr,omitempty"` // rpc address; empty for the local node
	// Share is 1 on the machine that serves a script, 0 on its helpers and
	// for a command profile.
	Share float64 `json:"share,omitempty"`
}

// Roles of a LeaseNode.
const (
	RoleHost   = "host"
	RoleHelper = "helper"
)

// leaseNodesOf is in's machines with their roles, host first, built once per
// instance. The host is the machine the instance serves from; every other
// node is a helper.
func (c *schedCore) leaseNodesOf(in *inst) []LeaseNode {
	if in.leaseNodes != nil {
		return in.leaseNodes
	}
	if in.script != nil { // script.go: the serving role's node is the host, every other role's a helper
		var out, helpers []LeaseNode
		if in.script.local { // the serving role on the scheduler's machine
			id, name := c.serverMachine()
			out = append(out, LeaseNode{ID: id, Name: name, Role: RoleHost, Share: 1})
		}
		for _, pn := range in.placement.Nodes {
			if pn.ID == in.placement.Host {
				out = append(out, LeaseNode{ID: string(pn.ID), Name: c.nodeName(pn.ID), Role: RoleHost, Addr: pn.Addr, Share: 1})
				continue
			}
			helpers = append(helpers, LeaseNode{ID: string(pn.ID), Name: c.nodeName(pn.ID), Role: RoleHelper, Addr: pn.Addr})
		}
		in.leaseNodes = append(out, helpers...)
		return in.leaseNodes
	}
	// a command profile runs on the scheduler's machine
	for _, pn := range in.placement.Nodes {
		in.leaseNodes = append(in.leaseNodes, LeaseNode{ID: string(pn.ID), Name: c.nodeName(pn.ID), Role: RoleHost, Addr: pn.Addr})
	}
	return in.leaseNodes
}

// serverMachine is the scheduler's own machine as an instance member: the
// local node of the view (its id and name), else the configured local node
// name.
func (c *schedCore) serverMachine() (id, name string) {
	for nid, n := range c.raw {
		if n.Local {
			id = string(nid)
			break
		}
	}
	name = c.cfg.LocalNodeName()
	switch {
	case id == "" && name == "":
		return "scheduler", "scheduler"
	case id == "":
		return name, name
	case name == "":
		return id, c.nodeName(core.NodeID(id))
	}
	return id, name
}
