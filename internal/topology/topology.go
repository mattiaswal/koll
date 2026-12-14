// Package topology builds the network graph from what each device
// reports about its LLDP neighbors.
package topology

import (
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/mattiaswal/koll/internal/device"
)

// Device is one managed device as input to Build. Info is nil when the
// device could not be read.
type Device struct {
	ID      string
	Address string
	Info    *device.Info
	Error   string
}

type Node struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Managed bool   `json:"managed"`
	// Address is where a managed device is reached. For an unmanaged
	// neighbor it is the LLDP management address, if it sent one.
	Address string `json:"address,omitempty"`
	// Addresses is every address an unmanaged neighbor may answer on,
	// the most likely first. The one it advertises is not always one
	// that can be reached from here. The others are what the managed
	// devices have seen its MAC address answer for.
	Addresses []string     `json:"addresses,omitempty"`
	Error     string       `json:"error,omitempty"`
	Info      *device.Info `json:"info,omitempty"`
	// Found says how a node that does not speak LLDP is known: "wifi"
	// for a client of an access point, "mac" for an address a bridge
	// has learned on a port. All that is known of it is MAC, and the
	// addresses the MAC has answered for.
	Found string `json:"found,omitempty"`
	MAC   string `json:"mac,omitempty"`
}

type End struct {
	Node string `json:"node"`
	Port string `json:"port,omitempty"`
}

type Link struct {
	A End `json:"a"`
	B End `json:"b"`
	// VLANs is every VLAN that either end has on its port. It is only
	// filled in for ends that are managed.
	VLANs []LinkVLAN `json:"vlans,omitempty"`
	// Mismatch is set when both ends are known and some VLAN does not
	// get across, see LinkVLAN.
	Mismatch bool `json:"mismatch,omitempty"`
	// Wifi is set on a radio link.
	Wifi *Wifi `json:"wifi,omitempty"`
}

// Wifi describes a radio link. Kind is "ap" for a station on an access
// point and "mesh" for two mesh peers. A and B are the link quality as
// each end reports it, nil for an end that reports nothing.
type Wifi struct {
	Kind string        `json:"kind"`
	SSID string        `json:"ssid,omitempty"`
	A    *device.Radio `json:"a,omitempty"`
	B    *device.Radio `json:"b,omitempty"`
}

// LinkVLAN is how one VLAN is carried at each end of a link: "tagged",
// "untagged", or empty when that end does not have it.
type LinkVLAN struct {
	VID int    `json:"vid"`
	A   string `json:"a,omitempty"`
	B   string `json:"b,omitempty"`
	// Mismatch is set when the VLAN does not get across the link.
	// The ends agreeing is fine. So is an untagged port facing a
	// port with no VLANs at all: the frames are untagged on the wire
	// and a plain port takes them as they are. Anything else loses
	// traffic, such as a tagged VLAN the other end does not have, or
	// untagged facing a port that puts untagged frames in another
	// VLAN or in none.
	Mismatch bool `json:"mismatch,omitempty"`
}

type Graph struct {
	Nodes []Node `json:"nodes"`
	Links []Link `json:"links"`
	Nets  []Net  `json:"nets"`
}

// Net is one IP network and the interfaces that have an address in it.
type Net struct {
	Prefix  string      `json:"prefix"`
	Members []NetMember `json:"members"`
}

type NetMember struct {
	Node    string `json:"node"`
	Port    string `json:"port"`
	Address string `json:"address"`
}

// nets groups the addresses of all devices by network. Loopback and
// link-local addresses say nothing about the network and are left out,
// and so are host addresses, a /32 or /128.
func nets(devs []Device) []Net {
	by := map[netip.Prefix]*Net{}
	var order []netip.Prefix
	for _, d := range devs {
		if d.Info == nil {
			continue
		}
		for _, i := range d.Info.Interfaces {
			for _, a := range i.Addresses {
				p, err := netip.ParsePrefix(a)
				if err != nil {
					continue
				}
				ip := p.Addr()
				if ip.IsLoopback() || ip.IsLinkLocalUnicast() || p.Bits() == ip.BitLen() {
					continue
				}
				n := p.Masked()
				if by[n] == nil {
					by[n] = &Net{Prefix: n.String()}
					order = append(order, n)
				}
				by[n].Members = append(by[n].Members, NetMember{Node: d.ID, Port: i.Name, Address: ip.String()})
			}
		}
	}
	sort.Slice(order, func(a, b int) bool {
		x, y := order[a], order[b]
		if x.Addr().Is4() != y.Addr().Is4() {
			return x.Addr().Is4()
		}
		if c := x.Addr().Compare(y.Addr()); c != 0 {
			return c < 0
		}
		return x.Bits() < y.Bits()
	})
	out := []Net{}
	for _, n := range order {
		out = append(out, *by[n])
	}
	return out
}

// ipOf is the IP address in an address a device is reached on, which
// may have brackets around it or a port after it.
func ipOf(a string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(a); err == nil {
		return ap.Addr(), true
	}
	ip, err := netip.ParseAddr(strings.Trim(a, "[]"))
	return ip, err == nil
}

// shared says how close an address is to a managed device. 0 is in the
// network the device itself is reached on, which is known to work from
// here. 1 is in another network the device has an interface in. 2 is
// neither, or not known.
func shared(d Device, addr string) int {
	ip, ok := ipOf(addr)
	if !ok || d.Info == nil {
		return 2
	}
	own, _ := ipOf(d.Address)
	best := 2
	for _, i := range d.Info.Interfaces {
		for _, a := range i.Addresses {
			p, err := netip.ParsePrefix(a)
			if err != nil || !p.Contains(ip) {
				continue
			}
			if own.IsValid() && p.Contains(own) {
				return 0
			}
			best = 1
		}
	}
	return best
}

// isMAC tells a MAC address, as NormMAC writes it, from other text. A
// chassis or port ID can be either.
func isMAC(s string) bool {
	if len(s) != 17 {
		return false
	}
	for i, c := range s {
		if i%3 == 2 {
			if c != ':' {
				return false
			}
		} else if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// Build matches LLDP neighbors against the managed devices. A neighbor
// that is not managed becomes an unmanaged node, so the user can see it
// and add it. What does not speak LLDP is found from the clients of the
// access points and from the MAC tables of the bridges, see Node.Found.
func Build(devs []Device) *Graph {
	g := &Graph{Nodes: []Node{}, Links: []Link{}, Nets: nets(devs)}

	byMAC := map[string]string{}  // any MAC of a device -> device ID
	byName := map[string]string{} // hostname -> device ID
	// A device that has not been read has no name and no MAC address
	// to know it by. Its neighbors still hear it, and tell its address.
	unread := map[string]string{} // address -> device ID
	for _, d := range devs {
		n := Node{ID: d.ID, Label: d.Address, Managed: true, Address: d.Address, Error: d.Error, Info: d.Info}
		if d.Info == nil {
			unread[hostOf(d.Address)] = d.ID
		}
		if d.Info != nil {
			if d.Info.Hostname != "" {
				n.Label = d.Info.Hostname
				byName[d.Info.Hostname] = d.ID
			}
			if d.Info.ChassisMAC != "" {
				byMAC[d.Info.ChassisMAC] = d.ID
			}
			for _, i := range d.Info.Interfaces {
				if i.MAC != "" && i.MAC != "00:00:00:00:00:00" {
					byMAC[i.MAC] = d.ID
				}
			}
		}
		g.Nodes = append(g.Nodes, n)
	}
	info := map[string]*device.Info{}
	for _, d := range devs {
		info[d.ID] = d.Info
	}

	links := map[string]*Link{}
	unmanaged := map[string]*Node{}
	macs := map[string]map[string]bool{} // unmanaged node -> its MAC addresses
	via := map[string][]string{}         // unmanaged node -> the devices that see it

	// sighting is one end's view of a link between two managed devices.
	// The local port is certain. The peer port is a guess from the LLDP
	// port-id and is empty when the port-id does not single out a port.
	type sighting struct {
		from, port, to, guess string
		used                  bool
	}
	var seen []*sighting

	for _, d := range devs {
		if d.Info == nil {
			continue
		}
		// How many neighbors each port hears, to tell a port with one
		// device behind it from one that hears a whole network.
		heard := map[string]int{}
		for _, nb := range d.Info.Neighbors {
			heard[nb.LocalPort]++
		}
		for _, nb := range d.Info.Neighbors {
			peer, ok := byMAC[nb.ChassisID]
			if !ok && nb.SystemName != "" {
				peer, ok = byName[nb.SystemName]
			}
			// A wifi station has one link, to its access point. But
			// the access point relays LLDP between its stations, so a
			// station hears the others as if they were neighbors. Only
			// the access point itself counts. When the access point is
			// not managed there is no telling which neighbor it is,
			// unless there is just one.
			if w := port(d.Info, nb.LocalPort); w != nil && w.Wifi != nil && w.Wifi.Mode == "station" {
				if ap, managed := byMAC[w.Wifi.BSSID]; managed {
					if !ok || peer != ap {
						continue
					}
				} else if heard[nb.LocalPort] > 1 {
					continue
				}
			}
			if !ok {
				for _, a := range nb.MgmtAddresses {
					if peer, ok = unread[a]; ok {
						// The mesh knows it by the same addresses.
						for _, m := range []string{nb.ChassisID, device.NormMAC(nb.PortID)} {
							if isMAC(m) && byMAC[m] == "" {
								byMAC[m] = peer
							}
						}
						break
					}
				}
			}
			// An access point remembers a neighbor for as long as the
			// neighbor said to, two minutes as a rule. A station that
			// has moved to another access point would be on both until
			// then. The list of stations is right at once.
			if w := port(d.Info, nb.LocalPort); w != nil && w.Wifi != nil && w.Wifi.Mode == "access-point" {
				if mac := device.NormMAC(nb.PortID); isMAC(mac) && !slices.ContainsFunc(w.Wifi.Peers, func(p device.WifiPeer) bool { return p.MAC == mac }) {
					continue
				}
			}
			if ok {
				if peer != d.ID {
					seen = append(seen, &sighting{d.ID, nb.LocalPort, peer, resolvePort(info[peer], nb.PortID), false})
				}
				continue
			}
			id := nb.ChassisID
			if id == "" {
				id = nb.SystemName
			}
			if id == "" {
				continue
			}
			id = "n:" + id
			if unmanaged[id] == nil {
				label := nb.SystemName
				if label == "" {
					label = nb.ChassisID
				}
				unmanaged[id] = &Node{ID: id, Label: label}
			}
			for _, a := range nb.MgmtAddresses {
				if !slices.Contains(unmanaged[id].Addresses, a) {
					unmanaged[id].Addresses = append(unmanaged[id].Addresses, a)
				}
			}
			if !slices.Contains(via[id], d.ID) {
				via[id] = append(via[id], d.ID)
			}
			for _, m := range []string{nb.ChassisID, device.NormMAC(nb.PortID)} {
				if isMAC(m) {
					if macs[id] == nil {
						macs[id] = map[string]bool{}
					}
					macs[id][m] = true
				}
			}
			local, remote := End{d.ID, nb.LocalPort}, End{id, nb.PortID}
			links[key(local, remote)] = &Link{A: local, B: remote}
		}
	}

	// Pair each sighting with the peer's sighting of the same link. The
	// two local ports then give both ends for certain.
	for _, s := range seen {
		if s.used {
			continue
		}
		s.used = true
		a, b := End{s.from, s.port}, End{s.to, s.guess}
		for _, r := range seen {
			if r.used || r.from != s.to || r.to != s.from {
				continue
			}
			if (r.guess == "" || r.guess == s.port) && (s.guess == "" || s.guess == r.port) {
				r.used = true
				b.Port = r.port
				break
			}
		}
		links[key(a, b)] = &Link{A: a, B: b}
	}

	// Wifi links come from the radio state, not LLDP. An access point
	// knows its stations by MAC, a station knows the BSSID it is on,
	// and mesh points know their peers.
	wifiPort := func(id, mac string) string {
		name := ""
		if info[id] != nil {
			for _, i := range info[id].Interfaces {
				if i.MAC == mac && (name == "" || i.Wifi != nil) {
					name = i.Name
				}
			}
		}
		return name
	}
	radio := func(a, b End, kind, ssid string, seen device.Radio) {
		k := key(a, b)
		l := links[k]
		if l == nil {
			l = &Link{A: a, B: b}
			links[k] = l
		}
		if l.Wifi == nil {
			l.Wifi = &Wifi{Kind: kind}
		}
		if l.Wifi.SSID == "" {
			l.Wifi.SSID = ssid
		}
		if l.A == a {
			l.Wifi.A = &seen
		} else {
			l.Wifi.B = &seen
		}
	}
	stranger := func(mac, label string) string {
		id := "n:" + mac
		if unmanaged[id] == nil {
			unmanaged[id] = &Node{ID: id, Label: label}
		}
		return id
	}
	// owner is the unmanaged node a MAC address belongs to, if it is
	// on the map already.
	owner := func(mac string) string {
		if unmanaged["n:"+mac] != nil {
			return "n:" + mac
		}
		for id, set := range macs {
			if set[mac] {
				return id
			}
		}
		return ""
	}
	// found puts a node that is only known by its MAC address on the
	// map, seen by device by.
	found := func(mac, how, by string) string {
		id := "n:" + mac
		unmanaged[id] = &Node{ID: id, Label: mac, Found: how, MAC: mac}
		macs[id] = map[string]bool{mac: true}
		via[id] = []string{by}
		return id
	}
	for _, d := range devs {
		if d.Info == nil {
			continue
		}
		for _, i := range d.Info.Interfaces {
			w := i.Wifi
			if w == nil {
				continue
			}
			local := End{d.ID, i.Name}
			switch w.Mode {
			case "station":
				if w.BSSID == "" {
					continue
				}
				if ap, ok := byMAC[w.BSSID]; ok {
					if ap != d.ID {
						radio(local, End{ap, wifiPort(ap, w.BSSID)}, "ap", w.SSID, w.Radio)
					}
					continue
				}
				// An access point that is not managed is still worth
				// showing, it is the way out for this device. LLDP
				// may have found it already, under its chassis ID.
				var known *Link
				for _, l := range links {
					if l.A == local && strings.HasPrefix(l.B.Node, "n:") {
						known = l
					}
				}
				if known != nil {
					r := w.Radio
					known.Wifi = &Wifi{Kind: "ap", SSID: w.SSID, A: &r}
					continue
				}
				label := w.SSID
				if label == "" {
					label = w.BSSID
				}
				radio(local, End{Node: stranger(w.BSSID, label)}, "ap", w.SSID, w.Radio)
			case "access-point", "mesh-point":
				kind := "ap"
				if w.Mode == "mesh-point" {
					kind = "mesh"
				}
				for _, p := range w.Peers {
					if peer, ok := byMAC[p.MAC]; ok {
						if peer != d.ID {
							radio(local, End{peer, wifiPort(peer, p.MAC)}, kind, w.SSID, p.Radio)
						}
						continue
					}
					// A peer that is on the map anyway, because it
					// speaks LLDP, has its link marked as the radio
					// link it is.
					known := false
					for _, l := range links {
						if l.A == local && device.NormMAC(l.B.Port) == p.MAC {
							r := p.Radio
							l.Wifi = &Wifi{Kind: kind, SSID: w.SSID, A: &r}
							known = true
						}
					}
					if known {
						continue
					}
					// An unknown mesh peer is part of the network.
					// An unknown station is a phone or a laptop.
					if kind == "mesh" {
						radio(local, End{Node: stranger(p.MAC, p.MAC)}, kind, w.SSID, p.Radio)
					} else if id := owner(p.MAC); id != "" {
						radio(local, End{Node: id}, kind, w.SSID, p.Radio)
					} else {
						radio(local, End{Node: found(p.MAC, "wifi", d.ID)}, kind, w.SSID, p.Radio)
					}
				}
			}
		}
	}

	// LLDP can know a link from one end only: the port it heard the
	// neighbor on, but not which port that is on the neighbor. When
	// the radio state has the same link with both ends, the LLDP one
	// says nothing more and would be drawn as a second link.
	for k, l := range links {
		if l.Wifi != nil || (l.A.Port != "" && l.B.Port != "") {
			continue
		}
		known, other := l.A, l.B.Node
		if known.Port == "" {
			known, other = l.B, l.A.Node
		}
		for _, w := range links {
			if w.Wifi == nil {
				continue
			}
			if (w.A == known && w.B.Node == other) || (w.B == known && w.A.Node == other) {
				delete(links, k)
				break
			}
		}
	}

	// What a bridge has learned is on the map where it is plugged in:
	// the port that does not lead on to another managed device. Behind
	// such a port every device further in learns the same address.
	onward := map[End]bool{}
	for _, l := range links {
		if !strings.HasPrefix(l.A.Node, "n:") && !strings.HasPrefix(l.B.Node, "n:") {
			onward[l.A], onward[l.B] = true, true
		}
	}
	at := map[string][]End{} // MAC -> the ports it is behind
	crowd := map[End]int{}   // port -> how many addresses are behind it
	var learned []string
	for _, d := range devs {
		if d.Info == nil {
			continue
		}
		for _, l := range d.Info.Learned {
			e := End{d.ID, l.Port}
			if onward[e] || byMAC[l.MAC] != "" || owner(l.MAC) != "" {
				continue
			}
			if at[l.MAC] == nil {
				learned = append(learned, l.MAC)
			}
			at[l.MAC] = append(at[l.MAC], e)
			crowd[e]++
		}
	}
	for _, mac := range learned {
		// Two managed devices can be connected without the link
		// being known, and then both have the address on a port.
		// The port with the fewest addresses behind it is the one
		// nearest to where it is plugged in.
		best := at[mac][0]
		for _, e := range at[mac][1:] {
			if crowd[e] < crowd[best] {
				best = e
			}
		}
		remote := End{Node: found(mac, "mac", best.Node)}
		links[key(best, remote)] = &Link{A: best, B: remote}
	}

	ids := make([]string, 0, len(unmanaged))
	for id := range unmanaged {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		n := unmanaged[id]
		// What it advertises comes first. Then the addresses the
		// managed devices have seen its MAC address answer for, in
		// their ARP and neighbor tables.
		for _, d := range devs {
			if d.Info == nil {
				continue
			}
			for _, h := range d.Info.Heard {
				if macs[id][h.MAC] && !slices.Contains(n.Addresses, h.IP) {
					n.Addresses = append(n.Addresses, h.IP)
				}
			}
		}
		// An address in a network the neighbor shares with the device
		// that sees it is the one most likely to answer, so those go
		// first. The rest keep their order.
		rank := func(a string) int {
			best := 2
			for _, d := range devs {
				if slices.Contains(via[id], d.ID) {
					best = min(best, shared(d, a))
				}
			}
			return best
		}
		sort.SliceStable(n.Addresses, func(a, b int) bool { return rank(n.Addresses[a]) < rank(n.Addresses[b]) })
		if len(n.Addresses) > 0 {
			n.Address = n.Addresses[0]
			// An address says more than a MAC address does.
			if n.Found != "" {
				n.Label = strings.Trim(n.Address, "[]")
			}
		}
		// A name says more still: the one it asked a DHCP server
		// with, else the one it gives itself over mDNS.
		if n.Found != "" {
			if name := called(devs, n); name != "" {
				n.Label = name
			}
		}
		g.Nodes = append(g.Nodes, *n)
	}

	keys := make([]string, 0, len(links))
	for k := range links {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		l := *links[k]
		annotate(&l, info)
		g.Links = append(g.Links, l)
	}
	return g
}

// called is the name the managed devices know a found node by. A name
// for its MAC address is surer than one for an address it has, since an
// address moves on to the next host.
func called(devs []Device, n *Node) string {
	byIP := ""
	for _, d := range devs {
		if d.Info == nil {
			continue
		}
		for _, name := range d.Info.Names {
			if name.MAC != "" && name.MAC == n.MAC {
				return name.Name
			}
			if byIP == "" && name.IP != "" && slices.ContainsFunc(n.Addresses, func(a string) bool { return strings.Trim(a, "[]") == name.IP }) {
				// A lease that names another MAC address is for
				// whoever had the address before.
				if name.MAC == "" {
					byIP = name.Name
				}
			}
		}
	}
	return byIP
}

// annotate fills in the VLANs of a link from the port at each end.
func annotate(l *Link, info map[string]*device.Info) {
	a, b := port(info[l.A.Node], l.A.Port), port(info[l.B.Node], l.B.Port)
	modes := map[int]*LinkVLAN{}
	var vids []int
	add := func(p *device.Interface, set func(*LinkVLAN, string)) {
		if p == nil {
			return
		}
		for _, v := range p.VLANs {
			if modes[v.VID] == nil {
				modes[v.VID] = &LinkVLAN{VID: v.VID}
				vids = append(vids, v.VID)
			}
			mode := "untagged"
			if v.Tagged {
				mode = "tagged"
			}
			set(modes[v.VID], mode)
		}
	}
	add(a, func(v *LinkVLAN, m string) { v.A = m })
	add(b, func(v *LinkVLAN, m string) { v.B = m })
	sort.Ints(vids)
	for _, vid := range vids {
		v := *modes[vid]
		if a != nil && b != nil && v.A != v.B {
			plainB := v.A == "untagged" && len(b.VLANs) == 0
			plainA := v.B == "untagged" && len(a.VLANs) == 0
			v.Mismatch = !plainA && !plainB
		}
		l.Mismatch = l.Mismatch || v.Mismatch
		l.VLANs = append(l.VLANs, v)
	}
}

func port(info *device.Info, name string) *device.Interface {
	if info == nil || name == "" {
		return nil
	}
	for i := range info.Interfaces {
		if info.Interfaces[i].Name == name {
			return &info.Interfaces[i]
		}
	}
	return nil
}

// resolvePort turns an LLDP port-id into an interface name on the peer.
// The port-id is either the interface name or the interface MAC. Ports
// on a switch often share one MAC, and then the answer is empty.
func resolvePort(peer *device.Info, portID string) string {
	if peer == nil {
		return ""
	}
	for _, i := range peer.Interfaces {
		if i.Name == portID {
			return i.Name
		}
	}
	// A bridge and the VLAN interfaces on it have a MAC address too,
	// often that of a member port, but a neighbor is never on them.
	mac, name := device.NormMAC(portID), ""
	for _, i := range peer.Interfaces {
		if i.Type == "bridge" || i.Type == "vlan" || i.Type == "loopback" {
			continue
		}
		if i.MAC != "" && i.MAC == mac {
			if name != "" {
				return ""
			}
			name = i.Name
		}
	}
	return name
}

// key is the same for a link no matter which end reported it.
func key(a, b End) string {
	x, y := a.Node+"\x00"+a.Port, b.Node+"\x00"+b.Port
	if x > y {
		x, y = y, x
	}
	return strings.Join([]string{x, y}, "\x01")
}

// hostOf is the host in a device address, without scheme, port or
// brackets.
func hostOf(address string) string {
	if _, rest, ok := strings.Cut(address, "://"); ok {
		address = rest
	}
	address, _, _ = strings.Cut(address, "/")
	if h, _, err := net.SplitHostPort(address); err == nil {
		return h
	}
	return strings.Trim(address, "[]")
}
