package topology_test

import (
	"context"
	"slices"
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

// Two stations on one access point hear each other's LLDP, because the
// access point relays it. That is not a link between them. Each has one
// link, to the access point.
func TestStationsAreNotNeighbors(t *testing.T) {
	const apMAC, xenaMAC, laptopMAC = "02:00:00:00:01:10", "02:00:00:00:02:10", "48:45:e6:da:62:4d"
	ap := topology.Device{ID: "jaffa", Info: &device.Info{
		Hostname: "jaffa",
		Interfaces: []device.Interface{{Name: "wifi1-home", MAC: apMAC, Wifi: &device.Wifi{
			Mode: "access-point", SSID: "home",
			Peers: []device.WifiPeer{
				{MAC: xenaMAC, Radio: device.Radio{Signal: -39}},
				{MAC: laptopMAC, Radio: device.Radio{Signal: -55}},
			},
		}}},
		// The access point hears both stations, and they are its
		// neighbors for real.
		Neighbors: []device.Neighbor{
			{LocalPort: "wifi1-home", ChassisID: xenaMAC, PortID: xenaMAC, SystemName: "xena"},
			{LocalPort: "wifi1-home", ChassisID: "a8:2b:dd:11:44:db", PortID: laptopMAC, SystemName: "tollan"},
		},
	}}
	xena := topology.Device{ID: "xena", Info: &device.Info{
		Hostname: "xena",
		Interfaces: []device.Interface{{Name: "wifi0", MAC: xenaMAC, Wifi: &device.Wifi{
			Mode: "station", SSID: "home", BSSID: apMAC, Radio: device.Radio{Signal: -41},
		}}},
		// xena hears the access point, and the laptop through it.
		Neighbors: []device.Neighbor{
			{LocalPort: "wifi0", ChassisID: apMAC, PortID: apMAC, SystemName: "jaffa"},
			{LocalPort: "wifi0", ChassisID: "a8:2b:dd:11:44:db", PortID: laptopMAC, SystemName: "tollan"},
		},
	}}
	g := topology.Build([]topology.Device{ap, xena})

	if len(g.Nodes) != 3 || len(g.Links) != 2 {
		t.Fatalf("got %d nodes and %d links, want 3 and 2: %+v", len(g.Nodes), len(g.Links), g.Links)
	}
	for _, l := range g.Links {
		if l.A.Node == "xena" && l.B.Node != "jaffa" || l.B.Node == "xena" && l.A.Node != "jaffa" {
			t.Errorf("xena is linked to something else than its access point: %+v", l)
		}
		if l.Wifi == nil || l.Wifi.SSID != "home" {
			t.Errorf("link is not marked as wifi: %+v", l)
		}
		// The laptop is not managed, but the access point knows how
		// well it hears it.
		if l.B.Node != "xena" && l.A.Node != "xena" && (l.Wifi == nil || l.Wifi.A == nil || l.Wifi.A.Signal != -55) {
			t.Errorf("link to the laptop has no signal: %+v", l.Wifi)
		}
	}

	// With the access point not managed, a station that hears several
	// devices cannot tell which one is the access point, so none of
	// them is drawn as its neighbor. The access point is still there,
	// known by its BSSID.
	g = topology.Build([]topology.Device{xena})
	if len(g.Nodes) != 2 || len(g.Links) != 1 || g.Links[0].Wifi == nil || g.Nodes[1].Label != "home" {
		t.Fatalf("station alone: %+v %+v", g.Nodes, g.Links)
	}
}

// Two mesh points know each other from the radio, with both ends. LLDP
// knows the same link from one end only: jaffa heard tauri on backhaul,
// but the port ID tauri sends is the MAC its bridge and VLAN interfaces
// share, so it names no port, and tauri has not heard jaffa. That is
// one link, not two.
func TestOneEndedLLDPOnWifiLink(t *testing.T) {
	const jaffaMAC, tauriMAC, tauriBridge = "12:13:37:13:37:99", "22:13:37:13:37:99", "02:00:00:b0:03:00"
	mesh := func(mac, peer string) *device.Wifi {
		return &device.Wifi{Mode: "mesh-point", SSID: "backhaul", Peers: []device.WifiPeer{{MAC: peer, Radio: device.Radio{Signal: -74}}}}
	}
	jaffa := topology.Device{ID: "jaffa", Info: &device.Info{
		Hostname:   "jaffa",
		Interfaces: []device.Interface{{Name: "backhaul", Type: "wifi", MAC: jaffaMAC, Wifi: mesh(jaffaMAC, tauriMAC)}},
		Neighbors:  []device.Neighbor{{LocalPort: "backhaul", ChassisID: tauriBridge, PortID: tauriBridge}},
	}}
	tauri := topology.Device{ID: "tauri", Info: &device.Info{
		Hostname: "tauri",
		Interfaces: []device.Interface{
			{Name: "backhaul", Type: "wifi", MAC: tauriMAC, Wifi: mesh(tauriMAC, jaffaMAC)},
			{Name: "br0", Type: "bridge", MAC: tauriBridge},
			{Name: "home", Type: "vlan", MAC: tauriBridge},
		},
	}}
	g := topology.Build([]topology.Device{jaffa, tauri})
	if len(g.Links) != 1 {
		t.Fatalf("got %d links, want 1: %+v", len(g.Links), g.Links)
	}
	l := g.Links[0]
	if l.Wifi == nil || l.Wifi.Kind != "mesh" || l.A.Port != "backhaul" || l.B.Port != "backhaul" {
		t.Fatalf("unexpected link %+v", l)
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

// A neighbor advertises one address, and it is not always one that can
// be reached. The managed device has seen the neighbor's MAC address
// answer for another one. Both are offered, the advertised one first.
func TestUnmanagedAddresses(t *testing.T) {
	g := topology.Build([]topology.Device{{ID: "d1", Address: "192.168.0.1", Info: &device.Info{
		Hostname:   "tollan",
		ChassisMAC: "02:00:00:00:00:01",
		Interfaces: []device.Interface{{Name: "e1", MAC: "02:00:00:00:00:01"}},
		Neighbors: []device.Neighbor{{
			LocalPort: "e1", ChassisID: "d6:52:fc:ab:39:0e", PortID: "70:5a:6f:5a:10:bf", SystemName: "nox",
			MgmtAddress: "10.0.0.2", MgmtAddresses: []string{"10.0.0.2"},
		}},
		Heard: []device.Heard{
			{IP: "192.168.0.2", MAC: "d6:52:fc:ab:39:0e"},
			{IP: "192.168.0.7", MAC: "02:00:00:00:00:77"}, // someone else
			{IP: "192.168.3.2", MAC: "70:5a:6f:5a:10:bf"}, // answers with the MAC of the port
			{IP: "10.0.0.2", MAC: "d6:52:fc:ab:39:0e"},    // known already
		},
	}}})
	for _, n := range g.Nodes {
		if n.Label != "nox" {
			continue
		}
		want := []string{"10.0.0.2", "192.168.0.2", "192.168.3.2"}
		if n.Address != "10.0.0.2" || len(n.Addresses) != len(want) {
			t.Fatalf("address %q, addresses %v, want %v", n.Address, n.Addresses, want)
		}
		for i := range want {
			if n.Addresses[i] != want[i] {
				t.Fatalf("addresses %v, want %v", n.Addresses, want)
			}
		}
		return
	}
	t.Fatal("nox is not on the map")
}

// Of the addresses a neighbor may have, the ones in a network it shares
// with the device that sees it go first, and first of those the network
// that device is itself reached on.
func TestUnmanagedAddressOrder(t *testing.T) {
	g := topology.Build([]topology.Device{{ID: "d1", Address: "192.168.0.1", Info: &device.Info{
		Hostname:   "tollan",
		ChassisMAC: "02:00:00:00:00:01",
		Interfaces: []device.Interface{
			{Name: "e1", MAC: "02:00:00:00:00:01"},
			{Name: "vlan3", Addresses: []string{"192.168.3.1/24"}},
			{Name: "vlan99", Addresses: []string{"192.168.0.1/24", "fe80::1/64"}},
		},
		Neighbors: []device.Neighbor{{
			LocalPort: "e1", ChassisID: "d6:52:fc:ab:39:0e", SystemName: "nox",
			MgmtAddress: "10.0.0.2", MgmtAddresses: []string{"10.0.0.2", "192.168.3.2", "192.168.0.2", "[2001:db8::2]"},
		}},
	}}})
	for _, n := range g.Nodes {
		if n.Label != "nox" {
			continue
		}
		want := []string{"192.168.0.2", "192.168.3.2", "10.0.0.2", "[2001:db8::2]"}
		if n.Address != want[0] || !slices.Equal(n.Addresses, want) {
			t.Fatalf("address %q, addresses %v, want %v", n.Address, n.Addresses, want)
		}
		return
	}
	t.Fatal("nox is not on the map")
}

// A laptop that moves from one access point to another is still a
// neighbor of the first for a while. It is a station of the second
// only, and that is where its link is.
func TestRoamedStation(t *testing.T) {
	const laptop = "48:45:e6:da:62:4d"
	ap := func(name, mac string, stations ...device.WifiPeer) topology.Device {
		return topology.Device{ID: name, Info: &device.Info{
			Hostname: name,
			Interfaces: []device.Interface{{Name: "wifi1-home", MAC: mac, Wifi: &device.Wifi{
				Mode: "access-point", SSID: "home", Peers: stations,
			}}},
			Neighbors: []device.Neighbor{
				{LocalPort: "wifi1-home", ChassisID: "a8:2b:dd:11:44:db", PortID: laptop, SystemName: "tollan"},
			},
		}}
	}
	g := topology.Build([]topology.Device{
		ap("jaffa", "02:00:00:00:01:10"),
		ap("tauri", "02:00:00:00:02:10", device.WifiPeer{MAC: laptop, Radio: device.Radio{Signal: -74}}),
	})
	if len(g.Links) != 1 {
		t.Fatalf("got %d links, want 1: %+v", len(g.Links), g.Links)
	}
	if l := g.Links[0]; l.A.Node != "tauri" && l.B.Node != "tauri" {
		t.Errorf("the link is not to the access point the laptop is on: %+v", l)
	}
}

// A device that cannot be read is still heard by its neighbors, by
// LLDP and as a mesh peer. It is one node on the map, not one for the
// device, one for the neighbor and one for the peer.
func TestUnreadDeviceIsOneNode(t *testing.T) {
	const mesh = "12:13:37:13:37:99"
	point := func(name, mac string) topology.Device {
		return topology.Device{ID: name, Info: &device.Info{
			Hostname: name,
			Interfaces: []device.Interface{{Name: "backhaul", MAC: mac, Wifi: &device.Wifi{
				Mode: "mesh-point", SSID: "laser-backhaul",
				Peers: []device.WifiPeer{{MAC: mesh, Radio: device.Radio{Signal: -59}}},
			}}},
			Neighbors: []device.Neighbor{{
				LocalPort: "backhaul", ChassisID: "70:5a:6f:5a:08:14", PortID: mesh, SystemName: "jaffa",
				MgmtAddresses: []string{"192.168.0.2", "192.168.77.2"},
			}},
		}}
	}
	for _, jaffa := range []topology.Device{
		{ID: "d1", Address: "192.168.0.2", Error: "timeout"},
		{ID: "d1", Address: "https://192.168.77.2:8443", Error: "timeout"},
	} {
		g := topology.Build([]topology.Device{jaffa, point("tauri", "02:00:00:00:01:10"), point("nox", "02:00:00:00:02:10")})
		if len(g.Nodes) != 3 || len(g.Links) != 2 {
			t.Fatalf("%s: got %d nodes and %d links, want 3 and 2: %+v", jaffa.Address, len(g.Nodes), len(g.Links), g.Links)
		}
		for _, l := range g.Links {
			if l.A.Node != "d1" && l.B.Node != "d1" {
				t.Errorf("a link that is not to the device: %+v", l)
			}
			if l.Wifi == nil || l.Wifi.Kind != "mesh" {
				t.Errorf("not a mesh link: %+v", l)
			}
		}
	}

	// Not in the project at all, it is one unmanaged node.
	g := topology.Build([]topology.Device{point("tauri", "02:00:00:00:01:10"), point("nox", "02:00:00:00:02:10")})
	if len(g.Nodes) != 3 || len(g.Links) != 2 {
		t.Fatalf("unmanaged: got %d nodes and %d links, want 3 and 2: %+v", len(g.Nodes), len(g.Links), g.Links)
	}
}

// What does not speak LLDP is found where it is plugged in: a host
// from the MAC table of the switch it is on, and a phone from the
// stations of its access point. The switch further in learns the same
// addresses on the link between the two, and that is not where they
// are.
func TestFoundWithoutLLDP(t *testing.T) {
	n := sim.New()
	sw1, sw2 := n.Add("sw1", 4), n.Add("sw2", 6)
	n.Link(sw1, "e1", sw2, "e1")
	n.Host("pc1", sw2, "e4")
	host := n.Quiet(sw2, "e5")
	phone := n.Client(sw2, "guest")
	port := map[string]any{"infix-interfaces:bridge-port": map[string]any{"bridge": "br0"}}
	for _, d := range []*sim.Device{sw1, sw2} {
		d.SetConfig("br0", map[string]any{"type": "infix-if-type:bridge"})
		for _, p := range d.Ports {
			d.SetConfig(p, port)
		}
	}
	n.Start()
	defer n.Close()

	g := topology.Build([]topology.Device{{ID: "sw1", Info: probe(t, sw1)}, {ID: "sw2", Info: probe(t, sw2)}})
	if len(g.Nodes) != 5 || len(g.Links) != 4 {
		t.Fatalf("got %d nodes and %d links, want 5 and 4: %+v", len(g.Nodes), len(g.Links), g.Links)
	}
	for mac, want := range map[string]struct{ how, port string }{host: {"mac", "e5"}, phone: {"wifi", "wlan0"}} {
		i := slices.IndexFunc(g.Nodes, func(n topology.Node) bool { return n.MAC == mac })
		if i < 0 || g.Nodes[i].Found != want.how || g.Nodes[i].Managed {
			t.Fatalf("%s is not on the map as found by %s: %+v", mac, want.how, g.Nodes)
		}
		at := topology.End{Node: "sw2", Port: want.port}
		if !slices.ContainsFunc(g.Links, func(l topology.Link) bool {
			return l.A == at && l.B.Node == g.Nodes[i].ID && (l.Wifi != nil) == (want.how == "wifi")
		}) {
			t.Errorf("%s is not on %s of sw2: %+v", mac, want.port, g.Links)
		}
	}
}

// A found host is called what a DHCP server knows its MAC address as.
// One the server does not know is called what it says over mDNS, on an
// address it answers for. A lease for the address of another host does
// not name it.
func TestFoundIsNamed(t *testing.T) {
	const m1, m2, m3 = "02:00:00:00:02:01", "02:00:00:00:02:02", "02:00:00:00:02:03"
	a := &device.Info{
		Hostname: "a", ChassisMAC: "02:00:00:00:00:0a",
		Learned: []device.Learned{{MAC: m1, Port: "p1"}, {MAC: m2, Port: "p2"}, {MAC: m3, Port: "p3"}},
		Heard:   []device.Heard{{IP: "10.0.0.1", MAC: m1}, {IP: "10.0.0.2", MAC: m2}, {IP: "10.0.0.3", MAC: m3}},
		Names: []device.Named{
			{Name: "tv", MAC: m1, IP: "10.0.0.1"},
			{Name: "printer", IP: "10.0.0.2"},
			{Name: "gone", MAC: "02:00:00:00:02:99", IP: "10.0.0.3"},
		},
	}
	g := topology.Build([]topology.Device{{ID: "a", Info: a}})
	for mac, want := range map[string]string{m1: "tv", m2: "printer", m3: "10.0.0.3"} {
		i := slices.IndexFunc(g.Nodes, func(n topology.Node) bool { return n.MAC == mac })
		if i < 0 || g.Nodes[i].Label != want {
			t.Errorf("%s is not called %s: %+v", mac, want, g.Nodes)
		}
	}
}

// Two managed devices that are connected without the link being known
// both have the address on a port. It is put on the port with the
// fewest addresses behind it, and is named by the address it answers
// for.
func TestFoundOnTheNearestPort(t *testing.T) {
	const m1, m2, m3 = "02:00:00:00:01:01", "02:00:00:00:01:02", "02:00:00:00:01:03"
	a := &device.Info{
		Hostname: "a", ChassisMAC: "02:00:00:00:00:0a",
		Learned: []device.Learned{{MAC: m1, Port: "p1"}, {MAC: m2, Port: "p1"}, {MAC: m3, Port: "p1"}, {MAC: "02:00:00:00:00:0b", Port: "p1"}},
		Heard:   []device.Heard{{IP: "10.0.0.9", MAC: m1}},
	}
	b := &device.Info{
		Hostname: "b", ChassisMAC: "02:00:00:00:00:0b",
		Learned: []device.Learned{{MAC: m1, Port: "p5"}},
	}
	g := topology.Build([]topology.Device{{ID: "a", Info: a}, {ID: "b", Info: b}})
	if len(g.Nodes) != 5 || len(g.Links) != 3 {
		t.Fatalf("got %d nodes and %d links, want 5 and 3: %+v", len(g.Nodes), len(g.Links), g.Links)
	}
	i := slices.IndexFunc(g.Nodes, func(n topology.Node) bool { return n.MAC == m1 })
	if i < 0 || g.Nodes[i].Label != "10.0.0.9" {
		t.Fatalf("%s is not named by its address: %+v", m1, g.Nodes)
	}
	if !slices.ContainsFunc(g.Links, func(l topology.Link) bool {
		return l.A == topology.End{Node: "b", Port: "p5"} && l.B.Node == g.Nodes[i].ID
	}) {
		t.Errorf("%s is not on p5 of b: %+v", m1, g.Links)
	}
}
