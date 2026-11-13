package topology_test

import (
	"context"
	"testing"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/topology"
)

func probe(t *testing.T, d *sim.Device) *device.Info {
	t.Helper()
	info, err := device.Probe(context.Background(), restconf.New(d.Address(), sim.User, sim.Pass, false))
	if err != nil {
		t.Fatalf("probe %s: %v", d.Name, err)
	}
	return info
}

func TestDemoNetwork(t *testing.T) {
	n := sim.Demo()
	n.Devices[1].NoNMDA = true
	n.Start()
	defer n.Close()

	var devs []topology.Device
	for _, d := range n.Devices {
		info := probe(t, d)
		if info.Hostname != d.Name || info.Driver != device.DriverInfix || info.ChassisMAC == "" {
			t.Fatalf("%s: unexpected info %+v", d.Name, info)
		}
		devs = append(devs, topology.Device{ID: d.Name, Info: info})
	}

	g := topology.Build(devs)
	if len(g.Nodes) != 6 || len(g.Links) != 6 {
		t.Fatalf("got %d nodes and %d links, want 6 and 6", len(g.Nodes), len(g.Links))
	}
	want := topology.Link{A: topology.End{Node: "dist1", Port: "e3"}, B: topology.End{Node: "access1", Port: "e1"}}
	found := false
	for _, l := range g.Links {
		if (l.A == want.A && l.B == want.B) || (l.A == want.B && l.B == want.A) {
			found = true
		}
	}
	if !found {
		t.Fatalf("link dist1:e3 - access1:e1 missing in %+v", g.Links)
	}
}

// With only some devices managed, the rest show up as unmanaged nodes
// that carry the address to add them by.
func TestUnmanagedNeighbors(t *testing.T) {
	n := sim.Demo()
	n.Start()
	defer n.Close()

	g := topology.Build([]topology.Device{{ID: "d1", Info: probe(t, n.Devices[0])}})
	if len(g.Nodes) != 3 || len(g.Links) != 2 {
		t.Fatalf("got %d nodes and %d links, want 3 and 2", len(g.Nodes), len(g.Links))
	}
	for _, node := range g.Nodes[1:] {
		if node.Managed || node.Address == "" {
			t.Fatalf("unmanaged node is wrong: %+v", node)
		}
	}
}

// Switch ports often share the chassis MAC and send it as LLDP port-id.
// Two parallel links must still come out as two links with the right
// ports, taken from each side's local port.
func TestSharedPortMAC(t *testing.T) {
	mk := func(name, mac, peerMAC string) *device.Info {
		return &device.Info{
			Hostname:   name,
			ChassisMAC: mac,
			Interfaces: []device.Interface{{Name: "p1", MAC: mac}, {Name: "p2", MAC: mac}},
			Neighbors: []device.Neighbor{
				{LocalPort: "p1", ChassisID: peerMAC, PortID: peerMAC},
				{LocalPort: "p2", ChassisID: peerMAC, PortID: peerMAC},
			},
		}
	}
	g := topology.Build([]topology.Device{
		{ID: "a", Info: mk("a", "02:00:00:00:00:0a", "02:00:00:00:00:0b")},
		{ID: "b", Info: mk("b", "02:00:00:00:00:0b", "02:00:00:00:00:0a")},
	})
	if len(g.Links) != 2 {
		t.Fatalf("got %d links, want 2: %+v", len(g.Links), g.Links)
	}
	for _, l := range g.Links {
		if l.A.Port == "" || l.B.Port == "" || l.A.Node == l.B.Node {
			t.Fatalf("bad link %+v", l)
		}
	}
}

func TestUnreachableDevice(t *testing.T) {
	g := topology.Build([]topology.Device{{ID: "d1", Address: "192.0.2.1", Error: "timeout"}})
	if len(g.Nodes) != 1 || g.Nodes[0].Label != "192.0.2.1" || g.Nodes[0].Error == "" {
		t.Fatalf("unexpected graph %+v", g)
	}
}
