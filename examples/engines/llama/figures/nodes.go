package figures

import (
	"fmt"
	"slices"
	"strings"
)

// Which nodes a run measures on. A profile that names its nodes is measured
// on those. One over a group of nodes (group-split.star) is measured on its
// host and any of the group's nodes, free ones first: its figures belong to
// parts, not to nodes, so the nodes must be alike.

// Node is what a run reads of a node.
type Node struct {
	ID, Name, Platform string
	Device, Backend    string // its first device, as its agent reports it
	DeviceMiB          int64
	Shared             bool // that device's memory is system memory
	Hosts              bool // its agent can host llama-server
	HostLast           bool // its agent can name its own device last
	// Takes: it takes a load by itself now (active, not paused, not
	// excluded, placed, no no_auto node, generic launches).
	Takes bool
}

func (n Node) is(name string) bool { return n.ID == name || n.Name == name }

// sizeSpreadPct is how far the group's device sizes may lie apart. The
// figures do not depend on the size; one far off is another kind of node.
const sizeSpreadPct = 10

// Pick names the nodes to measure a profile with options opts on, the host
// first. busy are the ids of nodes that hold an instance now.
func Pick(opts map[string]any, nodes []Node, busy map[string]bool) ([]string, error) {
	if text(opts["group_platform"]) == "" {
		if n := text(opts["node"]); n != "" {
			return []string{n}, nil
		}
		var out []string
		for i := 1; text(opts[fmt.Sprintf("node_%d", i)]) != ""; i++ {
			out = append(out, text(opts[fmt.Sprintf("node_%d", i)]))
		}
		if len(out) < 2 {
			return nil, fmt.Errorf("its options name no node (node), no nodes (node_1, node_2 ...) and no group (group_platform): only a profile of single.star, group-split.star or split.star has figures")
		}
		return out, nil
	}

	platform, shared := text(opts["group_platform"]), text(opts["group_shared_memory"])
	workers, ok := whole(opts["workers"])
	if !ok || workers < 0 {
		return nil, fmt.Errorf("option workers %q is not a whole number", text(opts["workers"]))
	}
	host := text(opts["host"])
	var group []Node
	for _, n := range nodes {
		if n.Platform == platform && (shared == "" || shared == fmt.Sprint(n.Shared)) && (host == "" || !n.is(host)) {
			group = append(group, n)
		}
	}
	if err := alike(group); err != nil {
		return nil, err
	}
	// free nodes first, then by id: the same nodes for the same fleet
	group = sortedBy(slices.DeleteFunc(group, func(n Node) bool { return !n.Takes }), func(a, b Node) bool {
		if busy[a.ID] != busy[b.ID] {
			return busy[b.ID]
		}
		return a.ID < b.ID
	})
	var out []string
	if text(opts["host_from_group"]) == "true" {
		// group-split.star group_hosts: all hosts get one launch line, that
		// of the first by id, the ones that can name their device last first
		var first *Node
		for i, n := range group {
			if n.Hosts && n.Device != "" && (first == nil || n.HostLast && !first.HostLast || n.HostLast == first.HostLast && n.ID < first.ID) {
				first = &group[i]
			}
		}
		if first == nil {
			return nil, fmt.Errorf("no node on platform %s that takes new load now can host", platform)
		}
		like := *first
		i := slices.IndexFunc(group, func(n Node) bool { return n.Hosts && n.Device == like.Device && n.HostLast == like.HostLast })
		out = append(out, group[i].ID)
		group = slices.Delete(group, i, i+1)
	} else if host == "" {
		return nil, fmt.Errorf("its options give neither host nor host_from_group")
	} else {
		out = append(out, host)
	}
	if int64(len(group)) < workers {
		return nil, fmt.Errorf("it needs %d more node(s) of platform %s, and %d take new load now", workers, platform, len(group))
	}
	for _, n := range group[:workers] {
		out = append(out, n.ID)
	}
	return out, nil
}

// alike refuses a group whose nodes are of different kinds: figures
// measured on one would not hold on another.
func alike(group []Node) error {
	if len(group) == 0 {
		return nil
	}
	a := group[0]
	least, most := a, a
	for _, n := range group[1:] {
		if n.Device != a.Device || n.Backend != a.Backend || n.Shared != a.Shared {
			return fmt.Errorf("the group's nodes are of different kinds, so nothing is measured: %s and %s", kind(a), kind(n))
		}
		if n.DeviceMiB < least.DeviceMiB {
			least = n
		}
		if n.DeviceMiB > most.DeviceMiB {
			most = n
		}
	}
	if (most.DeviceMiB-least.DeviceMiB)*100 > most.DeviceMiB*sizeSpreadPct {
		return fmt.Errorf("the group's nodes are of different sizes (more than %d%% apart), so nothing is measured: %s and %s", sizeSpreadPct, kind(least), kind(most))
	}
	return nil
}

func kind(n Node) string {
	mem := "its own memory"
	if n.Shared {
		mem = "system memory"
	}
	return strings.TrimSpace(fmt.Sprintf("%s (%s %s, %d MiB, %s)", n.Name, n.Backend, n.Device, n.DeviceMiB, mem))
}
