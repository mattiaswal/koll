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

// The station on remote1 and the access point on access2 describe the
// same radio link, each with its own view of the signal.
func TestWifiLink(t *testing.T) {
	n := sim.DemoWifi()
	n.Start()
	defer n.Close()

	var devs []topology.Device
	for _, d := range n.Devices {
		devs = append(devs, topology.Device{ID: d.Name, Info: probe(t, d)})
	}
	g := topology.Build(devs)
	if len(g.Nodes) != 7 || len(g.Links) != 7 {
		t.Fatalf("got %d nodes and %d links, want 7 and 7", len(g.Nodes), len(g.Links))
	}
	radios := 0
	for _, l := range g.Links {
		if l.Wifi == nil {
			continue
		}
		radios++
		if l.A.Port != "wlan0" || l.B.Port != "wlan0" || l.Wifi.Kind != "ap" || l.Wifi.SSID != "backhaul" {
			t.Fatalf("unexpected wifi link %+v %+v", l, l.Wifi)
		}
		if l.Wifi.A == nil || l.Wifi.B == nil || l.Wifi.A.Signal == l.Wifi.B.Signal || l.Wifi.A.RxSpeed != l.Wifi.B.TxSpeed {
			t.Fatalf("wifi ends: %+v %+v", l.Wifi.A, l.Wifi.B)
		}
	}
	if radios != 1 {
		t.Fatalf("got %d wifi links, want 1", radios)
	}

	// With only the station managed, the access point is one unmanaged
	// node, not one from LLDP and another from the BSSID.
	g = topology.Build([]topology.Device{{ID: "remote1", Info: probe(t, n.Devices[6])}})
	if len(g.Nodes) != 2 || len(g.Links) != 1 || g.Links[0].Wifi == nil || g.Links[0].Wifi.A.Signal != -58 {
		t.Fatalf("station alone: %+v %+v", g.Nodes, g.Links)
	}
}

// The lab has a management network on every switch, a routed link
// between the cores and a network only core1 is on. IPv4 sorts first.
func TestNets(t *testing.T) {
	n := sim.Lab()
	n.Start()
	defer n.Close()

	var devs []topology.Device
	for _, d := range n.Devices {
		devs = append(devs, topology.Device{ID: d.Name, Info: probe(t, d)})
	}
	g := topology.Build(devs)
	want := map[string]int{"10.0.0.0/24": 10, "192.168.100.0/30": 2, "203.0.113.0/29": 1, "2001:db8:0:1::/64": 10}
	if len(g.Nets) != len(want) || g.Nets[0].Prefix != "10.0.0.0/24" || g.Nets[3].Prefix != "2001:db8:0:1::/64" {
		t.Fatalf("nets: %+v", g.Nets)
	}
	for _, net := range g.Nets {
		if len(net.Members) != want[net.Prefix] {
			t.Errorf("%s has %d members, want %d", net.Prefix, len(net.Members), want[net.Prefix])
		}
	}
	if m := g.Nets[1].Members[0]; m.Node != "core1" || m.Port != "e8" || m.Address != "192.168.100.1" {
		t.Errorf("first member of the routed link: %+v", m)
	}
}

// A VLAN that only one end has does not pass the link and is flagged.
func TestLinkVLANMismatch(t *testing.T) {
	sw := func(name, peer string, vlans ...device.PortVLAN) topology.Device {
		return topology.Device{ID: name, Info: &device.Info{
			Hostname:   name,
			Interfaces: []device.Interface{{Name: "e1", VLANs: vlans}},
			Neighbors:  []device.Neighbor{{LocalPort: "e1", SystemName: peer, PortID: "e1"}},
		}}
	}
	g := topology.Build([]topology.Device{
		sw("a", "b", device.PortVLAN{VID: 10, Tagged: true}, device.PortVLAN{VID: 20, Tagged: true}),
		sw("b", "a", device.PortVLAN{VID: 10, Tagged: true}),
	})
	if len(g.Links) != 1 {
		t.Fatalf("got %d links, want 1", len(g.Links))
	}
	l := g.Links[0]
	if !l.Mismatch || len(l.VLANs) != 2 || l.VLANs[0].Mismatch || !l.VLANs[1].Mismatch {
		t.Fatalf("unexpected link %+v", l)
	}

	tagged, untagged := func(vid int) device.PortVLAN { return device.PortVLAN{VID: vid, Tagged: true} },
		func(vid int) device.PortVLAN { return device.PortVLAN{VID: vid} }
	for _, tc := range []struct {
		name string
		a, b []device.PortVLAN
		want bool
	}{
		// An access port facing a port with no VLANs is how a switch
		// meets a host or a routed port. Nothing is wrong with it.
		{"access to plain port", []device.PortVLAN{untagged(10)}, nil, false},
		{"plain port to access", nil, []device.PortVLAN{untagged(10)}, false},
		{"access both ends", []device.PortVLAN{untagged(10)}, []device.PortVLAN{untagged(10)}, false},
		// A plain port does not understand tagged frames.
		{"tagged to plain port", []device.PortVLAN{tagged(10)}, nil, true},
		// Untagged frames end up in another VLAN at the far end.
		{"access in different VLANs", []device.PortVLAN{untagged(10)}, []device.PortVLAN{untagged(20)}, true},
		// The far end has VLANs but no untagged one to put them in.
		{"access to trunk without it", []device.PortVLAN{untagged(10)}, []device.PortVLAN{tagged(20)}, true},
		{"tagged one end, untagged the other", []device.PortVLAN{tagged(10)}, []device.PortVLAN{untagged(10)}, true},
	} {
		g := topology.Build([]topology.Device{sw("a", "b", tc.a...), sw("b", "a", tc.b...)})
		if got := g.Links[0].Mismatch; got != tc.want {
			t.Errorf("%s: mismatch %v, want %v (%+v)", tc.name, got, tc.want, g.Links[0].VLANs)
		}
	}
}
