package agent

import "fmt"

// --container-network values.
const (
	// ContainerNetworkPublish: each container launch gets its own network
	// namespace and its port is published on --container-publish-ip (the
	// node's address by default). Every agent before the flag did this.
	ContainerNetworkPublish = "publish"
	// ContainerNetworkSelf: each container launch joins the network
	// namespace of the agent's own container (Docker network mode
	// container:<id>) and nothing is published. The engine's port is then a
	// port of the agent's own address; nothing is on the host's interfaces.
	// The agent must run in a container, on a network the scheduler can
	// reach, without published ports of its own.
	ContainerNetworkSelf = "self"
)

// CheckContainerNetwork validates --container-network together with
// --container-publish-ip: "" and publish are today's mode; self publishes
// nothing, so a publish address with it is refused.
func CheckContainerNetwork(mode, publishIP string) error {
	switch mode {
	case "", ContainerNetworkPublish:
		return nil
	case ContainerNetworkSelf:
		if publishIP != "" {
			return fmt.Errorf("--container-network self publishes nothing; drop --container-publish-ip %s", publishIP)
		}
		return nil
	}
	return fmt.Errorf("--container-network %q: want %s or %s", mode, ContainerNetworkPublish, ContainerNetworkSelf)
}
