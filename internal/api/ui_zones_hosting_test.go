package api

import (
	"testing"
)

// znHostingStatus is the Zones test fleet with the scheduler's own machine
// (sched-host: local, excluded, so not a worker) hosting two models whose
// workers are consoles, as live did on 5 Dec: qwen4-35b ready with its
// 11.2 GiB input table in host memory, qwen3.6-35b ready with 0.9 GiB; and
// alpha hosted on its console node-a (host: node), which also holds 60% of
// it. Hosting is not switched off (the owner, 5 Dec).
func znHostingStatus() map[string]any {
	st := znStatus(znFleet())
	view := st["view"].(map[string]any)
	view["nodes"] = append(view["nodes"].([]any), map[string]any{"id": "sched-host", "hostname": "sched-host", "local": true, "online": true,
		"total_mib": 64 * 1024, "free_mib": 40 * 1024, "holder": "", "claimed_by": "", "excluded": true, "excluded_by": "sched-host",
		"quarantined": nil, "missing_since": nil, "free_at": nil, "settling": "", "settle_until": nil})
	is := st["instances"].([]any)
	for _, x := range is {
		if in := x.(map[string]any); in["profile"] == "alpha" {
			in["host"], in["host_node"] = "node", znMac(1)
		}
	}
	st["instances"] = append(is,
		map[string]any{"profile": "qwen4-35b", "state": "ready", "host": "server", "in_flight": 1, "parallel": 1, "ready_since": znIso(-10 * 60e9),
			"nodes": []any{map[string]any{"id": znMac(4), "role": "helper", "share": 1}}},
		map[string]any{"profile": "qwen3.6-35b", "state": "ready", "host": "server", "in_flight": 0, "parallel": 1, "ready_since": znIso(-10 * 60e9),
			"nodes": []any{}})
	return st
}

// The scheduler's machine and a console that host a model read "Hosting",
// with the models, on the Zones page, its
// zone panel and the Overview's zones list; a zone that neither works nor hosts (node-h, excluded) still
// reads "Switched off".
func TestUINextZonesHosting(t *testing.T) {
	st := znHostingStatus()
	f := znFetch(znFleet(), true)
	uiExec(t, znSpec(f,
		map[string]any{"name": "zones: the scheduler's machine hosts, a console hosts and works", "route": "#/zones", "status": st, "width": 1536,
			"text": map[string]any{
				"[data-zone='sched-host'] span.stx":       "Hosting · qwen3.6-35b, qwen4-35b · not a worker (exclude_nodes)",
				"[data-zone='" + znMac(1) + "'] span.stx": "Hosting · alpha · also a worker: 60%",
			},
			"expect": []string{"node-h", "Switched off"},
			"titles": []string{"Hosts qwen3.6-35b, qwen4-35b: its server runs on this machine."}},
		map[string]any{"name": "zones: the hosting machine's panel", "route": "#/zones?zone=sched-host", "status": st, "width": 1536,
			"page":      []string{"Hosting", "qwen4-35b"},
			"notOnPage": []string{"Nothing is loaded."},
			"pageHas":   []string{"aside.side [data-hosting='qwen4-35b']", "aside.side [data-hosting='qwen3.6-35b']"}},
		map[string]any{"name": "overview: the hosting machine", "route": "#/overview", "status": st, "width": 1536,
			"text": map[string]any{
				"div.zr[data-zone='sched-host'] [data-hosting]": "qwen3.6-35b, qwen4-35b · not a worker (exclude_nodes)",
			},
			"expect": []string{"Hosting"}},
	))
}
