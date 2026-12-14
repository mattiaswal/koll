// Package device reads what the tool needs to know about one device:
// identity, YANG modules, interfaces and LLDP neighbors.
package device

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mattiaswal/koll/internal/restconf"
)

// Driver names. A driver decides how intent such as a VLAN membership is
// written as config on the device.
const (
	DriverInfix   = "infix"   // infix-interfaces with its bridge submodule
	DriverDot1Q   = "dot1q"   // ieee802-dot1q-bridge
	DriverGeneric = "generic" // no known bridge model
)

type Info struct {
	Hostname   string      `json:"hostname"`
	Vendor     string      `json:"vendor,omitempty"`
	Model      string      `json:"model,omitempty"`
	Serial     string      `json:"serial,omitempty"`
	ChassisMAC string      `json:"chassisMac,omitempty"`
	Driver     string      `json:"driver"`
	Modules    int         `json:"modules"`
	Interfaces []Interface `json:"interfaces"`
	Neighbors  []Neighbor  `json:"neighbors"`
	// Heard is not sent to the page. It is there to find more
	// addresses for a neighbor than the one it advertises.
	Heard []Heard `json:"-"`
	// Learned is not sent to the page either. It is the MAC addresses
	// the bridges have learned, each with the port it is behind. Empty
	// for a device that does not let its MAC table be read.
	Learned []Learned `json:"-"`
	// Names is not sent to the page either. It is what the device
	// knows hosts on its networks to be called, see Named.
	Names []Named `json:"-"`
	// Software is nil for a device that does not report it.
	Software *Software `json:"software,omitempty"`
	// Config is "saved" when the running config is the same as the
	// startup config, and "unsaved" when it is not, so that a restart
	// would lose something. Empty when the device does not let both
	// be read.
	Config string `json:"config,omitempty"`
	// Alarms is the active alarms, worst first.
	Alarms []Alarm `json:"alarms,omitempty"`
	// HasAlarms is set for a device with the alarm model, whether it
	// has any alarms right now or not.
	HasAlarms bool `json:"hasAlarms,omitempty"`
	// Radios is the wifi radios of the device.
	Radios []WifiRadio `json:"radios,omitempty"`
}

// WifiRadio is the hardware that wifi interfaces sit on. Band is the
// one it is set to, such as 5GHz, and empty when it is not set. Bands
// is the ones it can do.
type WifiRadio struct {
	Name  string   `json:"name"`
	Band  string   `json:"band,omitempty"`
	Bands []string `json:"bands,omitempty"`
}

type Interface struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	OperStatus string `json:"operStatus"`
	// AdminStatus is down for an interface that is switched off in
	// config. Empty when the device does not say.
	AdminStatus string `json:"adminStatus,omitempty"`
	// Shelved is set for a port whose link-down alarm is put aside
	// in the tool's shelf on the device.
	Shelved bool   `json:"shelved,omitempty"`
	MAC     string `json:"mac,omitempty"`
	Bridge  string `json:"bridge,omitempty"`
	// Speed is in Mbit/s, zero when the device does not say.
	Speed  int    `json:"speed,omitempty"`
	Duplex string `json:"duplex,omitempty"`
	// STP is the spanning tree state of a bridge port, such as
	// forwarding or blocking.
	STP string `json:"stp,omitempty"`
	// VLANs is what the port is a member of in its bridge, read from
	// operational state.
	VLANs []PortVLAN `json:"vlans,omitempty"`
	Wifi  *Wifi      `json:"wifi,omitempty"`
	// Addresses is the IP addresses on the interface, each with its
	// prefix length, such as 10.0.0.1/24. It is what the interface
	// has now together with what is configured, since a configured
	// address is not in use while the interface has no link.
	Addresses []string `json:"addresses,omitempty"`
	// Configured is the addresses that are set in running config, as
	// opposed to ones the device got from DHCP or made up itself.
	Configured []string `json:"configured,omitempty"`
}

// ConfiguredAddresses reads the addresses set in running config, by
// interface name.
func ConfiguredAddresses(ctx context.Context, c *restconf.Client) (map[string][]string, error) {
	var cfg struct {
		Interfaces struct {
			Interface []struct {
				Name string `json:"name"`
				IPv4 ipOper `json:"ietf-ip:ipv4"`
				IPv6 ipOper `json:"ietf-ip:ipv6"`
			} `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if err := c.GetConfig(ctx, "ietf-interfaces:interfaces", &cfg); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, i := range cfg.Interfaces.Interface {
		if a := append(i.IPv4.addresses(), i.IPv6.addresses()...); len(a) > 0 {
			out[i.Name] = a
		}
	}
	return out, nil
}

type ipOper struct {
	Address []struct {
		IP     string `json:"ip"`
		Prefix int    `json:"prefix-length"`
	} `json:"address"`
	Neighbor []struct {
		IP  string `json:"ip"`
		MAC string `json:"link-layer-address"`
	} `json:"neighbor"`
}

// heard is the neighbor table as addresses to try. Link-local ones are
// left out, they cannot be reached from elsewhere.
func (o ipOper) heard() []Heard {
	var out []Heard
	for _, n := range o.Neighbor {
		ip, err := netip.ParseAddr(n.IP)
		if err != nil || ip.IsLinkLocalUnicast() || n.MAC == "" {
			continue
		}
		a := ip.String()
		if ip.Is6() {
			a = "[" + a + "]"
		}
		out = append(out, Heard{IP: a, MAC: NormMAC(n.MAC)})
	}
	return out
}

func (o ipOper) addresses() []string {
	var out []string
	for _, a := range o.Address {
		out = append(out, fmt.Sprintf("%s/%d", a.IP, a.Prefix))
	}
	return out
}

// Wifi is the operational state of a wifi interface.
type Wifi struct {
	// Mode is access-point, station, mesh-point or wds-link.
	Mode string `json:"mode"`
	// SSID is the network name, or the mesh ID of a mesh point.
	SSID string `json:"ssid,omitempty"`
	// Phy is the name of the radio the interface is on, such as
	// radio0, when the device says.
	Phy string `json:"phy,omitempty"`
	// BSSID is the access point a station is on, empty when it is
	// not connected.
	BSSID string `json:"bssid,omitempty"`
	// Radio is the station's own view of its link to the access point.
	Radio
	// Peers is the stations of an access point, or the peers of a
	// mesh point.
	Peers []WifiPeer `json:"peers,omitempty"`
}

// Radio is the quality of a wifi link as one end sees it. Signal is in
// dBm and the speeds in kbit/s. Zero means not reported.
type Radio struct {
	Signal  int `json:"signal,omitempty"`
	RxSpeed int `json:"rxSpeed,omitempty"`
	TxSpeed int `json:"txSpeed,omitempty"`
}

type WifiPeer struct {
	MAC string `json:"mac"`
	Radio
}

// wifiRadio is the leaves Infix uses wherever it reports link quality.
// The speeds are in units of 100 kbit/s.
type wifiRadio struct {
	Signal  int `json:"signal-strength"`
	RxSpeed int `json:"rx-speed"`
	TxSpeed int `json:"tx-speed"`
}

func (r wifiRadio) radio() Radio {
	return Radio{Signal: r.Signal, RxSpeed: r.RxSpeed * 100, TxSpeed: r.TxSpeed * 100}
}

type wifiPeers []struct {
	MAC string `json:"mac-address"`
	wifiRadio
}

func (ps wifiPeers) peers() []WifiPeer {
	var out []WifiPeer
	for _, p := range ps {
		out = append(out, WifiPeer{MAC: NormMAC(p.MAC), Radio: p.radio()})
	}
	return out
}

type wifiOper struct {
	Radio string `json:"radio"`
	AP    *struct {
		SSID     string `json:"ssid"`
		Stations struct {
			Station wifiPeers `json:"station"`
		} `json:"stations"`
	} `json:"access-point"`
	Station *struct {
		SSID  string `json:"ssid"`
		BSSID string `json:"bssid"`
		wifiRadio
	} `json:"station"`
	Mesh *struct {
		ID    string `json:"mesh-id"`
		Peers struct {
			Peer wifiPeers `json:"peer"`
		} `json:"peers"`
	} `json:"mesh-point"`
	WDS *struct {
		wifiRadio
	} `json:"wds-link"`
}

func (w *wifiOper) wifi() *Wifi {
	switch {
	case w == nil:
		return nil
	case w.AP != nil:
		return &Wifi{Mode: "access-point", SSID: w.AP.SSID, Phy: w.Radio, Peers: w.AP.Stations.Station.peers()}
	case w.Station != nil:
		return &Wifi{Mode: "station", SSID: w.Station.SSID, BSSID: NormMAC(w.Station.BSSID), Radio: w.Station.radio()}
	case w.Mesh != nil:
		return &Wifi{Mode: "mesh-point", SSID: w.Mesh.ID, Peers: w.Mesh.Peers.Peer.peers()}
	case w.WDS != nil:
		return &Wifi{Mode: "wds-link", Radio: w.WDS.radio()}
	}
	return nil
}

type PortVLAN struct {
	VID    int  `json:"vid"`
	Tagged bool `json:"tagged"`
}

// Neighbor is one LLDP neighbor seen on a local port.
type Neighbor struct {
	LocalPort   string `json:"localPort"`
	ChassisID   string `json:"chassisId"`
	PortID      string `json:"portId"`
	SystemName  string `json:"systemName,omitempty"`
	MgmtAddress string `json:"mgmtAddress,omitempty"`
	// MgmtAddresses is all the addresses the neighbor advertises, the
	// best first. MgmtAddress is the first of them.
	MgmtAddresses []string `json:"mgmtAddresses,omitempty"`
}

// Heard is an address the device has seen in use on one of its
// networks, with the MAC address that answered for it. It is a line of
// the ARP table, or of the neighbor table for IPv6.
type Heard struct {
	IP  string `json:"ip"`
	MAC string `json:"mac"`
}

// Learned is a line of the MAC table of a bridge: an address that
// frames have come from, and the port they came in on.
type Learned struct {
	MAC  string `json:"mac"`
	Port string `json:"port"`
}

// Named is a name a device knows for a host on one of its networks. A
// DHCP server has the name the host asked with, by MAC address and by
// the address it was given. mDNS has what the host calls itself, by
// address only.
type Named struct {
	Name string `json:"name"`
	MAC  string `json:"mac,omitempty"`
	IP   string `json:"ip,omitempty"`
}

// named reads the names an Infix device knows: the leases of its DHCP
// server and its table of mDNS neighbors. A device with neither has
// none.
func named(ctx context.Context, c *restconf.Client) []Named {
	var out []Named
	var dhcp struct {
		Server struct {
			Leases struct {
				Lease []struct {
					Address  string `json:"address"`
					MAC      string `json:"phys-address"`
					Hostname string `json:"hostname"`
				} `json:"lease"`
			} `json:"leases"`
		} `json:"infix-dhcp-server:dhcp-server"`
	}
	if err := c.GetOper(ctx, "infix-dhcp-server:dhcp-server", &dhcp); err == nil {
		for _, l := range dhcp.Server.Leases.Lease {
			if l.Hostname != "" {
				out = append(out, Named{Name: l.Hostname, MAC: NormMAC(l.MAC), IP: l.Address})
			}
		}
	}
	var mdns struct {
		MDNS struct {
			Neighbors struct {
				Neighbor []struct {
					Hostname string   `json:"hostname"`
					Address  []string `json:"address"`
				} `json:"neighbor"`
			} `json:"neighbors"`
		} `json:"infix-services:mdns"`
	}
	if err := c.GetOper(ctx, "infix-services:mdns", &mdns); err == nil {
		for _, n := range mdns.MDNS.Neighbors.Neighbor {
			name := strings.TrimSuffix(n.Hostname, ".local")
			for _, a := range n.Address {
				if name != "" {
					out = append(out, Named{Name: name, IP: a})
				}
			}
		}
	}
	return out
}

// learned reads the MAC table of bridge. Infix has it as an action,
// since the table is not operational data. The addresses of the device
// itself, the static ones and the group addresses are left out.
func learned(ctx context.Context, c *restconf.Client, bridge string) []Learned {
	var fdb struct {
		Entry []struct {
			Address string `json:"address"`
			Port    string `json:"port"`
			State   string `json:"state"`
		} `json:"entry"`
	}
	path := "ietf-interfaces:interfaces/interface=" + url.PathEscape(bridge) + "/infix-interfaces:bridge/get-forwarding-database"
	if err := c.Action(ctx, path, &fdb); err != nil {
		return nil
	}
	var out []Learned
	seen := map[Learned]bool{}
	for _, e := range fdb.Entry {
		l := Learned{MAC: NormMAC(e.Address), Port: e.Port}
		if e.State != "dynamic" || l.Port == "" || l.Port == bridge || len(l.MAC) != 17 || seen[l] {
			continue
		}
		// The lowest bit of the first byte is set in a group address.
		if b, err := strconv.ParseUint(l.MAC[:2], 16, 8); err != nil || b&1 != 0 {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	return out
}

// Probe reads Info from a device. Only the hostname and interface reads
// are required to succeed. Hardware and LLDP are optional models.
func Probe(ctx context.Context, c *restconf.Client) (*Info, error) {
	if err := c.Discover(ctx); err != nil {
		return nil, err
	}
	info := &Info{Driver: DriverGeneric}

	var sys struct {
		System struct {
			Hostname string `json:"hostname"`
		} `json:"ietf-system:system"`
	}
	if err := c.GetOper(ctx, "ietf-system:system", &sys); err != nil && !restconf.IsNotFound(err) {
		return nil, fmt.Errorf("system: %w", err)
	}
	info.Hostname = sys.System.Hostname

	mods, err := modules(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("yang-library: %w", err)
	}
	info.Modules = len(mods)
	switch {
	// The bridge model is a submodule of infix-interfaces. A device
	// that leaves submodules out of its library is still Infix.
	case mods["infix-if-bridge"] || mods["infix-interfaces"]:
		info.Driver = DriverInfix
	case mods["ieee802-dot1q-bridge"]:
		info.Driver = DriverDot1Q
	}

	var ifs struct {
		Interfaces struct {
			Interface []struct {
				Name       string `json:"name"`
				Type       string `json:"type"`
				OperStatus string `json:"oper-status"`
				Admin      string `json:"admin-status"`
				MAC        string `json:"phys-address"`
				BridgePort struct {
					Bridge string `json:"bridge"`
					STP    struct {
						CIST struct {
							State string `json:"state"`
						} `json:"cist"`
					} `json:"stp"`
				} `json:"infix-interfaces:bridge-port"`
				Bridge struct {
					VLANs struct {
						VLAN []struct {
							VID      int      `json:"vid"`
							Untagged []string `json:"untagged"`
							Tagged   []string `json:"tagged"`
						} `json:"vlan"`
					} `json:"vlans"`
				} `json:"infix-interfaces:bridge"`
				Ethernet struct {
					Speed  string `json:"speed"` // Gbit/s as a decimal
					Duplex string `json:"duplex"`
				} `json:"ieee802-ethernet-interface:ethernet"`
				Wifi *wifiOper `json:"infix-interfaces:wifi"`
				IPv4 ipOper    `json:"ietf-ip:ipv4"`
				IPv6 ipOper    `json:"ietf-ip:ipv6"`
			} `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if err := c.GetOper(ctx, "ietf-interfaces:interfaces", &ifs); err != nil {
		return nil, fmt.Errorf("interfaces: %w", err)
	}
	// A bridge lists its member ports per VLAN. Turn that around to
	// the VLANs of each port.
	vlans := map[string][]PortVLAN{}
	for _, i := range ifs.Interfaces.Interface {
		for _, v := range i.Bridge.VLANs.VLAN {
			for _, p := range v.Untagged {
				vlans[p] = append(vlans[p], PortVLAN{VID: v.VID})
			}
			for _, p := range v.Tagged {
				vlans[p] = append(vlans[p], PortVLAN{VID: v.VID, Tagged: true})
			}
		}
	}
	for _, i := range ifs.Interfaces.Interface {
		out := Interface{
			Name:        i.Name,
			Type:        shortIdentity(i.Type),
			OperStatus:  i.OperStatus,
			AdminStatus: i.Admin,
			MAC:         NormMAC(i.MAC),
			Bridge:      i.BridgePort.Bridge,
			Duplex:      i.Ethernet.Duplex,
			STP:         i.BridgePort.STP.CIST.State,
			VLANs:       vlans[i.Name],
			Wifi:        i.Wifi.wifi(),
			Addresses:   append(i.IPv4.addresses(), i.IPv6.addresses()...),
		}
		if gbps, err := strconv.ParseFloat(i.Ethernet.Speed, 64); err == nil && gbps > 0 {
			out.Speed = int(gbps*1000 + 0.5)
		}
		sort.Slice(out.VLANs, func(a, b int) bool { return out.VLANs[a].VID < out.VLANs[b].VID })
		info.Interfaces = append(info.Interfaces, out)
		info.Heard = append(info.Heard, append(i.IPv4.heard(), i.IPv6.heard()...)...)
	}
	sort.Slice(info.Interfaces, func(a, b int) bool {
		return natLess(info.Interfaces[a].Name, info.Interfaces[b].Name)
	})
	// Optional. An older Infix does not have the action, and then only
	// what speaks LLDP or is on wifi is found.
	if info.Driver == DriverInfix {
		for _, i := range info.Interfaces {
			if i.Type == "bridge" {
				info.Learned = append(info.Learned, learned(ctx, c, i.Name)...)
			}
		}
		info.Names = named(ctx, c)
	}
	// Optional. Without it only the addresses in use are known.
	if conf, err := ConfiguredAddresses(ctx, c); err == nil {
		for n := range info.Interfaces {
			i := &info.Interfaces[n]
			i.Configured = conf[i.Name]
			for _, a := range i.Configured {
				if !slices.Contains(i.Addresses, a) {
					i.Addresses = append(i.Addresses, a)
				}
			}
		}
	}

	// Optional, and not worth failing the whole read for.
	info.Software, _ = ReadSoftware(ctx, c)
	info.Config = configState(ctx, c)
	if mods["ietf-alarms"] {
		info.HasAlarms = true
		info.Alarms, _ = ReadAlarms(ctx, c)
		if shelf, err := ReadShelf(ctx, c); err == nil {
			for n := range info.Interfaces {
				i := &info.Interfaces[n]
				i.Shelved = slices.Contains(shelf, ShelfName(i.Name))
			}
		}
	}

	if mods["ietf-hardware"] {
		var hw struct {
			Hardware struct {
				Component []struct {
					Name   string `json:"name"`
					Class  string `json:"class"`
					Vendor string `json:"mfg-name"`
					Model  string `json:"model-name"`
					Serial string `json:"serial-num"`
					MAC    string `json:"infix-hardware:phys-address"`
					Radio  struct {
						Band  string `json:"band"`
						Bands []struct {
							Name string `json:"name"`
						} `json:"bands"`
					} `json:"infix-hardware:wifi-radio"`
				} `json:"component"`
			} `json:"ietf-hardware:hardware"`
		}
		if err := c.GetOper(ctx, "ietf-hardware:hardware", &hw); err == nil {
			chassis := false
			for _, comp := range hw.Hardware.Component {
				switch shortIdentity(comp.Class) {
				case "chassis":
					if !chassis {
						info.Vendor, info.Model, info.Serial = comp.Vendor, comp.Model, comp.Serial
						info.ChassisMAC = NormMAC(comp.MAC)
						chassis = true
					}
				case "wifi":
					r := WifiRadio{Name: comp.Name, Band: comp.Radio.Band}
					for _, b := range comp.Radio.Bands {
						// Infix writes "5 GHz" here and "5GHz" where
						// the band is set. The latter is used.
						r.Bands = append(r.Bands, strings.ReplaceAll(b.Name, " ", ""))
					}
					info.Radios = append(info.Radios, r)
				}
			}
			sort.Slice(info.Radios, func(a, b int) bool { return natLess(info.Radios[a].Name, info.Radios[b].Name) })
		}
	}

	if mods["ieee802-dot1ab-lldp"] {
		var lldp struct {
			LLDP struct {
				Port []struct {
					Name   string `json:"name"`
					Remote []struct {
						ChassisID  string `json:"chassis-id"`
						PortID     string `json:"port-id"`
						SystemName string `json:"system-name"`
						Mgmt       []struct {
							Address string `json:"address"`
						} `json:"management-address"`
					} `json:"remote-systems-data"`
				} `json:"port"`
			} `json:"ieee802-dot1ab-lldp:lldp"`
		}
		if err := c.GetOper(ctx, "ieee802-dot1ab-lldp:lldp", &lldp); err == nil {
			for _, p := range lldp.LLDP.Port {
				for _, r := range p.Remote {
					n := Neighbor{
						LocalPort:  p.Name,
						ChassisID:  NormMAC(r.ChassisID),
						PortID:     r.PortID,
						SystemName: r.SystemName,
					}
					var addrs []string
					for _, m := range r.Mgmt {
						addrs = append(addrs, m.Address)
					}
					n.MgmtAddresses = mgmtAddresses(addrs)
					if len(n.MgmtAddresses) > 0 {
						n.MgmtAddress = n.MgmtAddresses[0]
					}
					info.Neighbors = append(info.Neighbors, n)
				}
			}
		}
	}
	return info, nil
}

// modules returns the set of YANG module and submodule names the device
// implements. It reads the RFC 8525 tree and falls back to the older
// modules-state.
func modules(ctx context.Context, c *restconf.Client) (map[string]bool, error) {
	set := map[string]bool{}

	var lib struct {
		Library struct {
			ModuleSet []struct {
				Module []yangModule `json:"module"`
			} `json:"module-set"`
		} `json:"ietf-yang-library:yang-library"`
	}
	err := c.GetOper(ctx, "ietf-yang-library:yang-library", &lib)
	if err == nil {
		for _, ms := range lib.Library.ModuleSet {
			for _, m := range ms.Module {
				m.addTo(set)
			}
		}
		if len(set) > 0 {
			return set, nil
		}
	} else if !restconf.IsNotFound(err) {
		return nil, err
	}

	var old struct {
		State struct {
			Module []yangModule `json:"module"`
		} `json:"ietf-yang-library:modules-state"`
	}
	if err := c.GetOper(ctx, "ietf-yang-library:modules-state", &old); err != nil {
		return nil, err
	}
	for _, m := range old.State.Module {
		m.addTo(set)
	}
	return set, nil
}

type yangModule struct {
	Name      string `json:"name"`
	Submodule []struct {
		Name string `json:"name"`
	} `json:"submodule"`
}

func (m yangModule) addTo(set map[string]bool) {
	set[m.Name] = true
	for _, s := range m.Submodule {
		set[s.Name] = true
	}
}

// mgmtAddresses turns what a neighbor advertises over LLDP into the
// addresses it may be reached on, the best first. The YANG model has
// the address as raw bytes in hex, C0A80001 for 192.168.0.1, and Infix
// sends it that way. An address in ordinary text is taken as it is.
// IPv4 comes first. A link-local address is of no use without knowing
// the interface and is left out.
func mgmtAddresses(addrs []string) []string {
	var v4, rest []string
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		ip, err := netip.ParseAddr(a)
		if raw, herr := hex.DecodeString(a); herr == nil && (len(raw) == 4 || len(raw) == 16) {
			ip, _ = netip.AddrFromSlice(raw)
			err = nil
		}
		switch {
		case err != nil:
			if a != "" {
				rest = append(rest, a)
			}
		case ip.IsLinkLocalUnicast():
		case ip.Is4():
			v4 = append(v4, ip.String())
		default:
			rest = append(rest, "["+ip.String()+"]")
		}
	}
	return append(v4, rest...)
}

// configState compares the running and the startup datastore. They are
// compared as data, so the order of names and the layout of the text
// do not matter.
//
// A plain container with nothing in it says nothing, and a device can
// have one in running and not in startup without anything having been
// changed. Infix does. So those are left out of the comparison. An
// empty presence container is a setting and is compared. To tell the
// two apart the YANG models are needed, and they are only read when
// empty containers are all that differs. If the device does not hand
// them out, empty containers are all left out.
func configState(ctx context.Context, c *restconf.Client) string {
	var running, startup any
	for name, into := range map[string]*any{"running": &running, "startup": &startup} {
		raw, err := c.Datastore(ctx, name)
		if err != nil || json.Unmarshal(raw, into) != nil {
			return ""
		}
	}
	switch {
	case reflect.DeepEqual(running, startup):
		return "saved"
	case !sameConfig(running, startup, nil):
		return "unsaved"
	case sameConfig(running, startup, presenceContainers(ctx, c)):
		return "saved"
	}
	return "unsaved"
}

// sameConfig compares two datastores, leaving out what holds no value.
// presence is the names of the containers that are a setting even when
// empty. With nil, no empty container counts.
func sameConfig(a, b any, presence map[string]bool) bool {
	a, _ = prune(a, presence)
	b, _ = prune(b, presence)
	return reflect.DeepEqual(a, b)
}

// prune removes what holds no value: empty plain containers, empty
// lists, and containers that only hold such. The second result is false
// when nothing is left. A null is a value, it is how a leaf of type
// empty is written.
func prune(v any, presence map[string]bool) (any, bool) {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			e, ok := prune(e, presence)
			// The name in the data may have the module in front.
			if _, isContainer := e.(map[string]any); !ok && isContainer && presence[k[strings.LastIndexByte(k, ':')+1:]] {
				ok = true
			}
			if ok {
				out[k] = e
			}
		}
		return out, len(out) > 0
	case []any:
		out := []any{}
		for _, e := range v {
			if e, ok := prune(e, presence); ok {
				out = append(out, e)
			}
		}
		return out, len(out) > 0
	}
	return v, true
}

// shortIdentity drops the module prefix from an identityref value.
func shortIdentity(s string) string {
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// NormMAC lowercases a MAC address and uses colons as separator, so
// addresses from different models compare equal. Other strings are
// returned lowercased.
func NormMAC(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) == 17 {
		return strings.ReplaceAll(s, "-", ":")
	}
	return s
}

// natLess orders names so that e2 sorts before e10.
func natLess(a, b string) bool {
	for a != "" && b != "" {
		ai, bi := digits(a), digits(b)
		if ai > 0 && bi > 0 {
			na, nb := strings.TrimLeft(a[:ai], "0"), strings.TrimLeft(b[:bi], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			a, b = a[ai:], b[bi:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digits(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}
