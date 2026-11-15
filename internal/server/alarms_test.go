package server_test

import (
	"testing"
)

type alarmTopo struct {
	Nodes []struct {
		ID, Label string
		Info      struct {
			Alarms []struct{ Severity, Type, Resource, Text, Since string }
		}
	}
}

// Every device's active alarms come with the topology, worst first.
// Switching off the ports that are not in use takes their alarms away.
func TestAlarms(t *testing.T) {
	s, n, ids := demo(t)
	dev(n, "core1").Alarms = map[string]string{"critical": "Power supply 2 failed", "warning": "Fan slow"}

	alarms := func() map[string][]struct{ Severity, Type, Resource, Text, Since string } {
		var topo alarmTopo
		post(t, s, "/api/refresh", nil, &topo, 200)
		out := map[string][]struct{ Severity, Type, Resource, Text, Since string }{}
		for _, node := range topo.Nodes {
			out[node.Label] = node.Info.Alarms
		}
		return out
	}

	a := alarms()
	// core1 has e3 to e8 without link, and the two of its own.
	core1 := a["core1"]
	if len(core1) != 8 || core1[0].Severity != "critical" || core1[0].Text != "Power supply 2 failed" ||
		core1[1].Severity != "major" || core1[7].Severity != "warning" {
		t.Fatalf("core1 alarms: %+v", core1)
	}
	if core1[1].Type != "link-down" || core1[1].Resource != "e3" || core1[1].Since == "" {
		t.Errorf("link-down alarm: %+v", core1[1])
	}
	if len(a["dist1"]) != 5 {
		t.Errorf("dist1 has %d alarms, want 5 for e4 to e8", len(a["dist1"]))
	}

	var list portLists
	post(t, s, "/api/ports/unused", map[string]any{}, &list, 200)
	ports := map[string][]string{}
	for _, d := range list.Devices {
		ports[d.ID] = d.Ports
	}
	post(t, s, "/api/ports/disable", map[string]any{"ports": ports}, nil, 200)

	a = alarms()
	if len(a["core1"]) != 2 || len(a["dist1"]) != 0 {
		t.Fatalf("after switching the unused ports off: core1 %+v, dist1 %+v", a["core1"], a["dist1"])
	}
	_ = ids
}
