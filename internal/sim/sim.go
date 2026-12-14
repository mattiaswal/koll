// Package sim runs fake RESTCONF devices on localhost. It backs the tests
// and the -sim flag, so the tool can be tried without hardware.
package sim

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	User = "admin"
	Pass = "admin"
)

type Network struct {
	Devices []*Device
	hosts   int
	quiet   []quiet
}

// quiet is a host that does not speak LLDP, on port of sw.
type quiet struct {
	host *Device
	sw   *Device
	port string
}

type Device struct {
	// leases and mdns are the names the device knows hosts by.
	leases, mdns []obj
	Name         string
	Ports        []string
	// NoNMDA makes the device answer 404 on /ds, like a server with
	// RFC 8040 only.
	NoNMDA bool
	// Password overrides Pass for this device.
	Password string
	// shelf is the alarm shelves in the config, as they were written.
	shelf []any
	// Alarms is alarms the device has besides the ones for ports
	// without link, as text by severity, such as "minor": "Fan slow".
	Alarms map[string]string
	// FailInstall makes an installation end with this error.
	FailInstall string
	// FailBoot makes the device come back on its old software after
	// a restart.
	FailBoot bool
	// StuckDataplane makes the device take changes into its
	// configuration and answer that all went well, without putting
	// them into effect. Real devices do this when applying fails
	// after the configuration was accepted.
	StuckDataplane bool
	// DropRestarts is how many restart requests the device does not
	// act on, as when the request never reaches it.
	DropRestarts int
	// WobblyBootTime makes the boot time differ by a second from one
	// read to the next, as on a device that works it out from its
	// clock every time it is asked.
	WobblyBootTime bool
	// NoUpload makes the device one with software from before a
	// bundle could be uploaded to it. It fetches the bundle from a URL.
	NoUpload bool
	// LoseUpload is the piece of an upload, counted from one, that the
	// device stores without the answer getting back.
	LoseUpload int
	// TooFast is how many pieces of an upload the device turns away
	// for being asked too often, as Infix does above ten requests a
	// second.
	TooFast int
	// DropUpload is the piece after which the device drops the upload,
	// as it does when no piece has come for five minutes.
	DropUpload int
	// SlowInstall is how much longer an installation takes.
	SlowInstall time.Duration
	// LateBootOrder is how long after the installer is done the boot
	// order shows what it wrote.
	LateBootOrder time.Duration
	// NoStreams makes the device refuse subscriptions to
	// notifications, as Infix did before it served the streams.
	NoStreams bool
	// Busy makes the device refuse to open a stream, as Infix does
	// for a client that has too many open already.
	Busy bool
	// LosePatch is the number of a change that is never sent on a
	// stream, as when a connection drops one.
	LosePatch int
	// OnWrite is called when the device gets a change to its
	// configuration, before it takes it.
	OnWrite func()
	// Modules overrides the YANG module list.
	Modules []string
	// Advertise is addresses the device sends over LLDP ahead of the
	// one it answers on, as a device does that has several and picks
	// one the manager has no route to.
	Advertise []string

	// Country is the regulatory domain of the radios, "00" when it
	// is not set, as on a device out of the box.
	Country string

	index  int
	net    *Network
	wifi   map[string]*radio // wifi ports by name
	radios map[string]*phy   // wifi radios by name
	keys   map[string]obj    // symmetric keys in the keystore by name
	peers  map[string]peer
	srv    *httptest.Server
	ssh    net.Listener

	subMu sync.Mutex
	subs  map[string]*subscription // streams that clients have asked for
	nsub  int
	ended int // subscriptions that a client has ended

	mu       sync.Mutex
	ifcfg    map[string]obj // running interface config by name
	sw       *software
	accepted map[string]obj // config that was taken but not put into effect
	puts     []time.Time    // when running was replaced as a whole
	patched  time.Time      // when the interface config was last written to
	startup  []byte         // last datastore written to startup
	boot     []byte         // the config the device started with
}

type peer struct {
	dev  *Device
	port string
}

// radio is the wifi side of a port. An access point has stations, a
// station has ap set, and a mesh point has peers.
type radio struct {
	ssid     string
	ap       *Device
	stations []*Device
	mesh     bool
	peers    []*Device
}

// phy is a wifi radio as hardware. band is what it is set to.
type phy struct {
	band  string
	bands []string
}

// Radio gives the device a wifi radio that can do bands. It is set to
// band, or to none when band is empty.
func (d *Device) Radio(name, band string, bands ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.radios == nil {
		d.radios = map[string]*phy{}
	}
	if d.Country == "" {
		d.Country = "SE"
	}
	d.radios[name] = &phy{band: band, bands: bands}
}

// Keys is the names of the symmetric keys in the keystore.
func (d *Device) Keys() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.keys))
}

// RadioBand is the band a radio is set to.
func (d *Device) RadioBand(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.radios[name]; r != nil {
		return r.band
	}
	return ""
}

func New() *Network { return &Network{} }

// Add creates a device with ports e1..eN.
func (n *Network) Add(name string, ports int) *Device {
	d := &Device{Name: name, index: len(n.Devices) + 1, net: n, peers: map[string]peer{}, wifi: map[string]*radio{}, sw: newSoftware()}
	for i := 1; i <= ports; i++ {
		d.Ports = append(d.Ports, fmt.Sprintf("e%d", i))
	}
	d.ifcfg = map[string]obj{"lo": {"name": "lo", "type": "infix-if-type:loopback"}}
	for _, p := range d.Ports {
		d.ifcfg[p] = obj{"name": p, "type": "infix-if-type:ethernet"}
	}
	n.Devices = append(n.Devices, d)
	return d
}

// Link connects port ap on a to port bp on b.
func (n *Network) Link(a *Device, ap string, b *Device, bp string) {
	a.peers[ap] = peer{b, bp}
	b.peers[bp] = peer{a, ap}
}

// Addr puts an IP address such as 10.0.0.1/24 on an interface. A name
// that is not a port becomes a VLAN interface.
func (d *Device) Addr(iface, cidr string) {
	ip, bits, _ := strings.Cut(cidr, "/")
	var n int
	fmt.Sscan(bits, &n)
	if d.ifcfg[iface] == nil {
		d.ifcfg[iface] = obj{"name": iface, "type": "infix-if-type:vlan"}
	}
	fam := "ietf-ip:ipv4"
	if strings.Contains(ip, ":") {
		fam = "ietf-ip:ipv6"
	}
	merge(d.ifcfg[iface], obj{fam: obj{"address": []any{obj{"ip": ip, "prefix-length": n}}}})
}

// Host plugs an end device, such as a PC, into a switch port. It shows
// up through LLDP only. It has no RESTCONF and no management address,
// so it can never be managed.
func (n *Network) Host(name string, sw *Device, port string) {
	n.hosts++
	h := &Device{Name: name, index: 100 + n.hosts}
	sw.peers[port] = peer{h, "eth0"}
}

// Quiet plugs in an end device that does not speak LLDP. The switches
// only know it by the MAC address their bridges learn. It gives the MAC
// address.
func (n *Network) Quiet(sw *Device, port string) string {
	n.hosts++
	h := &Device{index: 100 + n.hosts}
	n.quiet = append(n.quiet, quiet{h, sw, port})
	return h.chassisMAC()
}

// Lease makes d a DHCP server that has given the host with mac an
// address, and has its name.
func (d *Device) Lease(mac, ip, name string) {
	d.leases = append(d.leases, obj{"address": ip, "phys-address": mac, "hostname": name, "expires": "never"})
}

// MDNS makes d have heard a host call itself name over mDNS, on ips.
func (d *Device) MDNS(name string, ips ...string) {
	d.mdns = append(d.mdns, obj{"hostname": name + ".local", "address": ips})
}

// Client puts a station that does not speak LLDP, such as a phone, on
// the access point on ap. It gives the MAC address.
func (n *Network) Client(ap *Device, ssid string) string {
	if ap.wifi["wlan0"] == nil {
		ap.Ports = append(ap.Ports, "wlan0")
		ap.wifi["wlan0"] = &radio{ssid: ssid}
		ap.ifcfg["wlan0"] = obj{"name": "wlan0", "type": "infix-if-type:wifi"}
	}
	n.hosts++
	h := &Device{index: 100 + n.hosts}
	ap.wifi["wlan0"].stations = append(ap.wifi["wlan0"].stations, h)
	return h.wlanMAC()
}

// toward is the port of d that leads to device to, empty when there is
// no way there.
func (d *Device) toward(to *Device) string {
	seen := map[*Device]bool{d: true}
	type step struct {
		dev   *Device
		first string
	}
	queue := []step{{d, ""}}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		if at.dev == to {
			return at.first
		}
		for _, p := range at.dev.Ports {
			pe, ok := at.dev.peers[p]
			if !ok || seen[pe.dev] {
				continue
			}
			seen[pe.dev] = true
			first := at.first
			if first == "" {
				first = p
			}
			queue = append(queue, step{pe.dev, first})
		}
	}
	return ""
}

// fdb is the MAC table of bridge br: the bridge itself, the neighbor on
// each of its ports, the stations of its access point, and the quiet
// hosts on the port that leads to them.
func (d *Device) fdb(br string) []obj {
	in := func(port string) bool {
		bp, _ := d.ifcfg[port]["infix-interfaces:bridge-port"].(obj)
		return bp != nil && bp["bridge"] == br
	}
	out := []obj{{"address": d.chassisMAC(), "port": br, "state": "local"}}
	add := func(mac, port string) {
		if port != "" && in(port) {
			out = append(out, obj{"address": mac, "vid": 1, "port": port, "state": "dynamic", "age": 3})
		}
	}
	for _, p := range d.Ports {
		if pe, ok := d.peers[p]; ok {
			add(pe.dev.chassisMAC(), p)
		}
		if w := d.wifi[p]; w != nil {
			for _, s := range w.stations {
				add(s.wlanMAC(), p)
			}
		}
	}
	for _, q := range d.net.quiet {
		port := q.port
		if q.sw != d {
			port = d.toward(q.sw)
		}
		add(q.host.chassisMAC(), port)
	}
	return out
}

// Wifi puts station sta on an access point on ap. Both get a wlan0
// port, which also carries LLDP so the station can be found.
func (n *Network) Wifi(ap, sta *Device, ssid string) {
	for _, d := range []*Device{ap, sta} {
		if d.wifi["wlan0"] == nil {
			d.Ports = append(d.Ports, "wlan0")
			d.wifi["wlan0"] = &radio{ssid: ssid}
			d.ifcfg["wlan0"] = obj{"name": "wlan0", "type": "infix-if-type:wifi"}
		}
	}
	ap.wifi["wlan0"].stations = append(ap.wifi["wlan0"].stations, sta)
	sta.wifi["wlan0"].ap = ap
	n.Link(ap, "wlan0", sta, "wlan0")
}

// Mesh makes a and b peers in a mesh. Each gets a mesh0 port, which is
// one port however many peers it has.
func (n *Network) Mesh(a, b *Device, id string) {
	for _, d := range []*Device{a, b} {
		if d.wifi["mesh0"] == nil {
			d.Ports = append(d.Ports, "mesh0")
			d.wifi["mesh0"] = &radio{ssid: id, mesh: true}
			d.ifcfg["mesh0"] = obj{"name": "mesh0", "type": "infix-if-type:wifi"}
		}
	}
	a.wifi["mesh0"].peers = append(a.wifi["mesh0"].peers, b)
	b.wifi["mesh0"].peers = append(b.wifi["mesh0"].peers, a)
}

// DemoWifi is Demo with one more switch that hangs on access2 by wifi.
func DemoWifi() *Network {
	n := Demo()
	n.Wifi(n.Devices[5], n.Add("remote1", 4), "backhaul")
	return n
}

// Lab is the network behind the -sim flag. It is deep enough that a
// VLAN between two access switches has to cross many others:
//
//	core1 ---- core2
//	  |          |
//	dist1 ---- dist2
//	  |          |
//	access1    access2
//	  |          |
//	access3    access4 ~wifi~ remote1
//	  |
//	access5
//
// Every access switch has a host or two plugged in, to have real ends
// to connect.
func Lab() *Network {
	n := New()
	sw := map[string]*Device{}
	for _, name := range []string{"core1", "core2", "dist1", "dist2", "access1", "access2", "access3", "access4", "access5"} {
		sw[name] = n.Add(name, 8)
	}
	n.Link(sw["core1"], "e1", sw["core2"], "e1")
	n.Link(sw["core2"], "e2", sw["dist2"], "e1")
	n.Link(sw["dist2"], "e2", sw["dist1"], "e2")
	n.Link(sw["dist1"], "e1", sw["core1"], "e2")
	n.Link(sw["dist1"], "e3", sw["access1"], "e1")
	n.Link(sw["dist2"], "e3", sw["access2"], "e1")
	n.Link(sw["access1"], "e2", sw["access3"], "e1")
	n.Link(sw["access3"], "e2", sw["access5"], "e1")
	n.Link(sw["access2"], "e2", sw["access4"], "e1")
	n.Wifi(sw["access4"], n.Add("remote1", 4), "backhaul")

	// One management network on all switches, a routed link between
	// the cores, and a network that only the first core is on.
	for i, d := range n.Devices {
		d.Addr("vlan1", fmt.Sprintf("10.0.0.%d/24", i+1))
		d.Addr("vlan1", fmt.Sprintf("2001:db8:0:1::%d/64", i+1))
	}
	sw["core1"].Addr("e8", "192.168.100.1/30")
	sw["core2"].Addr("e8", "192.168.100.2/30")
	sw["core1"].Addr("e7", "203.0.113.2/29")

	// A few alarms of their own, besides the ones every switch has
	// for its ports without link.
	sw["core2"].Alarms = map[string]string{"critical": "Power supply 2 failed"}
	sw["dist2"].Alarms = map[string]string{"minor": "Software update available"}
	sw["access1"].Alarms = map[string]string{"warning": "Temperature above normal"}

	// Access points: three with a radio for each of two bands, and one
	// whose only radio is not set up.
	for _, name := range []string{"access1", "access3", "access5"} {
		sw[name].Radio("radio0", "2.4GHz", "2.4GHz")
		sw[name].Radio("radio1", "5GHz", "5GHz", "6GHz")
	}
	sw["access2"].Radio("radio0", "", "2.4GHz", "5GHz")

	n.Host("pc1", sw["access1"], "e5")
	n.Host("pc2", sw["access2"], "e5")
	n.Host("camera1", sw["access3"], "e5")
	n.Host("pc3", sw["access4"], "e5")
	n.Host("pc4", sw["access5"], "e5")
	n.Host("printer1", sw["access5"], "e6")
	// Two phones, which do not speak LLDP.
	// One phone has a lease from the core, and so a name. The other
	// is only an address.
	sw["core1"].Lease(n.Client(sw["access4"], "backhaul"), "10.0.0.150", "phone-kitchen")
	n.Client(sw["access4"], "backhaul")
	return n
}

// SetStartup makes raw the startup config of the device, as when it has
// been changed and saved since a backup.
func (d *Device) SetStartup(raw []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startup = raw
}

// Replaced says when running was last replaced as a whole, and whether
// it ever was.
func (d *Device) Replaced() (time.Time, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.puts) == 0 {
		return time.Time{}, false
	}
	return d.puts[len(d.puts)-1], true
}

func (d *Device) wlanMAC() string { return d.portMAC(200) }
func (d *Device) meshMAC() string { return d.portMAC(201) }

func (n *Network) Start() {
	for _, d := range n.Devices {
		d.boot, _ = json.Marshal(obj{"ietf-interfaces:interfaces": obj{"interface": d.config()}})
		d.srv = httptest.NewTLSServer(d)
		if err := d.startSSH(); err != nil {
			panic(err)
		}
	}
}

func (n *Network) Close() {
	for _, d := range n.Devices {
		if d.srv != nil {
			// Closing waits for requests that are being served, and a
			// stream is one for as long as someone listens. So the
			// streams are ended first, and no new ones are taken.
			d.ServeStreams(false)
			d.dropStreams()
			d.srv.CloseClientConnections()
			d.srv.Close()
		}
		if d.ssh != nil {
			d.ssh.Close()
		}
	}
}

// Demo is a ring of four switches with two more hanging off it.
func Demo() *Network {
	n := New()
	var sw []*Device
	for _, name := range []string{"core1", "core2", "dist1", "dist2", "access1", "access2"} {
		sw = append(sw, n.Add(name, 8))
	}
	n.Link(sw[0], "e1", sw[1], "e1")
	n.Link(sw[1], "e2", sw[3], "e1")
	n.Link(sw[3], "e2", sw[2], "e2")
	n.Link(sw[2], "e1", sw[0], "e2")
	n.Link(sw[2], "e3", sw[4], "e1")
	n.Link(sw[3], "e3", sw[5], "e1")
	return n
}

// Address is host:port of the running device.
func (d *Device) Address() string {
	return strings.TrimPrefix(d.srv.URL, "https://")
}

func (d *Device) chassisMAC() string { return d.portMAC(0) }

func (d *Device) portMAC(i int) string {
	return fmt.Sprintf("02:00:00:00:%02x:%02x", d.index, i)
}

func (d *Device) modules() []string {
	if d.Modules != nil {
		return d.Modules
	}
	return []string{
		"ietf-system", "ietf-interfaces", "ietf-ip", "ietf-hardware",
		"ieee802-dot1ab-lldp", "infix-interfaces", "ietf-alarms",
	}
}

type obj = map[string]any

// oper returns the operational data for one top-level node.
func (d *Device) oper(node string) (any, bool) {
	has := func(mod string) bool {
		for _, m := range d.modules() {
			if m == mod {
				return true
			}
		}
		return false
	}

	switch node {
	case "infix-dhcp-server:dhcp-server":
		if d.leases == nil {
			return nil, false
		}
		return obj{"leases": obj{"lease": d.leases}}, true
	case "infix-services:mdns":
		if d.mdns == nil {
			return nil, false
		}
		return obj{"neighbors": obj{"neighbor": d.mdns}}, true
	case "ietf-alarms:alarms", "ietf-alarms:alarms/alarm-list":
		if !has("ietf-alarms") {
			return nil, false
		}
		// Like Infix, a port that is switched on and has no link is
		// an alarm. Switching it off is how to say it is not in use.
		var alarms []obj
		now := d.sw.bootTime.UTC().Format("2006-01-02T15:04:05Z")
		for _, p := range d.Ports {
			if _, linked := d.peers[p]; linked || d.ifcfg[p]["enabled"] == false || d.shelved(p) {
				continue
			}
			alarms = append(alarms, obj{
				"resource":      fmt.Sprintf("/ietf-interfaces:interfaces/interface[name='%s']", p),
				"alarm-type-id": "infix-alarms:link-down", "alarm-type-qualifier": "",
				"time-created": now, "last-raised": now, "is-cleared": false,
				"perceived-severity": "major", "alarm-text": "No link on " + p,
			})
		}
		for sev, text := range d.Alarms {
			alarms = append(alarms, obj{
				"resource": "/ietf-hardware:hardware", "alarm-type-id": "infix-alarms:external", "alarm-type-qualifier": sev,
				"time-created": now, "last-raised": now, "is-cleared": false,
				"perceived-severity": sev, "alarm-text": text,
			})
		}
		// The list says when it last changed. Here that is a mark that
		// is different whenever the alarms are.
		mark := ""
		for _, a := range alarms {
			mark += fmt.Sprint(a["resource"], a["perceived-severity"], a["alarm-text"], ";")
		}
		changed := fmt.Sprintf("%x", sha256.Sum256([]byte(mark)))[:16]
		if node == "ietf-alarms:alarms/alarm-list" {
			return obj{"number-of-alarms": len(alarms), "last-changed": changed}, true
		}
		return obj{"alarm-list": obj{"number-of-alarms": len(alarms), "last-changed": changed, "alarm": alarms}}, true

	case "ietf-system:system-state":
		return d.softwareState(), true

	case "ietf-system:system":
		return obj{"hostname": d.Name}, true

	case "ietf-yang-library:yang-library":
		var mods []obj
		for _, m := range d.modules() {
			mod := obj{"name": m, "revision": "2026-01-01"}
			if m == "infix-interfaces" {
				// Like real Infix, the bridge model is a submodule.
				mod["submodule"] = []obj{{"name": "infix-if-bridge", "revision": "2026-01-01"}}
			}
			mods = append(mods, mod)
		}
		return obj{"module-set": []obj{{"name": "complete", "module": mods}}}, true

	case "ietf-interfaces:interfaces":
		ifs := []obj{{"name": "lo", "type": "infix-if-type:loopback", "oper-status": "up"}}
		for i, p := range d.Ports {
			// A switch port with nothing plugged in says
			// lower-layer-down, like on real hardware.
			st, admin := "lower-layer-down", "up"
			if _, ok := d.peers[p]; ok {
				st = "up"
			}
			// A port that is switched off has no link, whatever is
			// plugged into it.
			if d.ifcfg[p]["enabled"] == false {
				st, admin = "down", "down"
			}
			o := obj{
				"name":         p,
				"type":         "infix-if-type:ethernet",
				"oper-status":  st,
				"admin-status": admin,
				"phys-address": d.portMAC(i + 1),
			}
			if w := d.wifi[p]; w != nil {
				o["type"] = "infix-if-type:wifi"
				o["phys-address"] = d.wlanMAC()
				if w.mesh {
					var peers []obj
					for _, p := range w.peers {
						peers = append(peers, obj{"mac-address": p.meshMAC(), "signal-strength": -55, "rx-speed": 5850, "tx-speed": 5850})
					}
					o["phys-address"] = d.meshMAC()
					o["infix-interfaces:wifi"] = obj{"mesh-point": obj{"mesh-id": w.ssid, "peers": obj{"peer": peers}}}
				} else if w.ap != nil {
					o["infix-interfaces:wifi"] = obj{"station": obj{
						"ssid": w.ssid, "bssid": w.ap.wlanMAC(), "signal-strength": -58, "rx-speed": 5850, "tx-speed": 4333,
					}}
				} else {
					var stas []obj
					for _, s := range w.stations {
						stas = append(stas, obj{
							"mac-address": s.wlanMAC(), "signal-strength": -61, "connected-time": 3600, "rx-speed": 4333, "tx-speed": 5850,
						})
					}
					o["infix-interfaces:wifi"] = obj{"access-point": obj{"ssid": w.ssid, "stations": obj{"station": stas}}}
				}
			} else if st == "up" {
				o["ieee802-ethernet-interface:ethernet"] = obj{"auto-negotiation": obj{"enable": true}, "speed": "1.000", "duplex": "full"}
			}
			if bp, ok := d.ifcfg[p]["infix-interfaces:bridge-port"].(obj); ok {
				port := obj{"bridge": bp["bridge"]}
				if st == "up" {
					port["stp"] = obj{"cist": obj{"state": "forwarding"}}
				}
				o["infix-interfaces:bridge-port"] = port
			}
			// Like Infix, an address is only in use, and so only in
			// operational state, while the port has link.
			for _, fam := range []string{"ietf-ip:ipv4", "ietf-ip:ipv6"} {
				if a, ok := d.ifcfg[p][fam]; ok && st == "up" {
					o[fam] = a
				}
			}
			ifs = append(ifs, o)
		}
		// Bridges and VLAN interfaces exist in config only.
		for _, c := range d.config() {
			name, _ := c["name"].(string)
			if name == "lo" || contains(d.Ports, name) {
				continue
			}
			o := obj{"name": name, "type": c["type"], "oper-status": "up"}
			for _, k := range []string{"infix-interfaces:bridge", "ietf-ip:ipv4", "ietf-ip:ipv6"} {
				if v, ok := c[k]; ok {
					o[k] = v
				}
			}
			// An access point that was made in config.
			if w, _ := c["infix-interfaces:wifi"].(obj); w != nil {
				if ap, _ := w["access-point"].(obj); ap != nil {
					o["infix-interfaces:wifi"] = obj{"radio": w["radio"], "access-point": obj{"ssid": ap["ssid"]}}
				}
				if bp, _ := c["infix-interfaces:bridge-port"].(obj); bp != nil {
					o["infix-interfaces:bridge-port"] = obj{"bridge": bp["bridge"]}
				}
			}
			ifs = append(ifs, o)
		}
		return obj{"interface": ifs}, true

	case "ietf-hardware:hardware":
		if !has("ietf-hardware") {
			return nil, false
		}
		comps := []obj{{
			"name":                        "mainboard",
			"class":                       "iana-hardware:chassis",
			"mfg-name":                    "Simulated",
			"model-name":                  fmt.Sprintf("sim-%dp", len(d.Ports)),
			"serial-num":                  fmt.Sprintf("SIM%04d", d.index),
			"infix-hardware:phys-address": d.chassisMAC(),
		}}
		for _, name := range slices.Sorted(maps.Keys(d.radios)) {
			r := d.radios[name]
			state := obj{"channel": "auto"}
			if r.band != "" {
				state["band"] = r.band
			}
			var bands []obj
			for i, b := range r.bands {
				bands = append(bands, obj{"band": fmt.Sprint(i + 1), "name": b})
			}
			state["bands"] = bands
			comps = append(comps, obj{"name": name, "class": "infix-hardware:wifi", "infix-hardware:wifi-radio": state})
		}
		hw := obj{"component": comps}
		if len(d.radios) > 0 {
			hw["infix-hardware:wifi"] = obj{"country-code": d.Country}
		}
		return hw, true

	case "ieee802-dot1ab-lldp:lldp":
		if !has("ieee802-dot1ab-lldp") {
			return nil, false
		}
		var ports []obj
		for _, p := range d.Ports {
			pe, ok := d.peers[p]
			if !ok {
				continue
			}
			remote := obj{
				"time-mark":       1,
				"remote-index":    1,
				"chassis-id":      strings.ToUpper(strings.ReplaceAll(pe.dev.chassisMAC(), ":", "-")),
				"port-id":         pe.port,
				"port-id-subtype": "interface-name",
				"system-name":     pe.dev.Name,
			}
			if pe.dev.srv != nil {
				var mgmt []obj
				for _, a := range append(slices.Clone(pe.dev.Advertise), pe.dev.Address()) {
					mgmt = append(mgmt, obj{"address-subtype": "ipv4", "address": a})
				}
				remote["management-address"] = mgmt
			}
			ports = append(ports, obj{
				"name":                p,
				"dest-mac-address":    "01-80-C2-00-00-0E",
				"remote-systems-data": []obj{remote},
			})
		}
		return obj{"port": ports}, true
	}
	return nil, false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// shelved says whether the link-down alarm of a port is shelved. As on
// Infix, a shelf names a resource by a pattern for its name, and one
// that names none takes them all.
func (d *Device) shelved(port string) bool {
	for _, s := range d.shelf {
		res, _ := s.(obj)["resource"].([]any)
		if len(res) == 0 {
			return true
		}
		for _, r := range res {
			if re, err := regexp.Compile("^(?:" + fmt.Sprint(r) + ")$"); err == nil && re.MatchString(port) {
				return true
			}
		}
	}
	return false
}

// config returns the running interface config, sorted by name.
func (d *Device) config() []obj {
	return configOf(d.ifcfg)
}

func configOf(cfg map[string]obj) []obj {
	names := make([]string, 0, len(cfg))
	for n := range cfg {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]obj, 0, len(names))
	for _, n := range names {
		out = append(out, cfg[n])
	}
	return out
}

// Config returns a copy of the running config of one interface, for
// tests to look at.
func (d *Device) Config(name string) map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	raw, _ := json.Marshal(d.ifcfg[name])
	var out map[string]any
	json.Unmarshal(raw, &out)
	return out
}

// SetConfig merges cfg into the running config of one interface.
func (d *Device) SetConfig(name string, cfg map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ifcfg[name] == nil {
		d.ifcfg[name] = obj{"name": name}
	}
	merge(d.ifcfg[name], cfg)
}

// Saved reports whether running has been copied to startup.
func (d *Device) Saved() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startup != nil
}

// merge does what a RESTCONF plain PATCH does: containers merge, lists
// merge by key, leaf-lists get the new values added.
func merge(dst, src obj) {
	for k, v := range src {
		switch v := v.(type) {
		case obj:
			sub, ok := dst[k].(obj)
			if !ok {
				sub = obj{}
				dst[k] = sub
			}
			merge(sub, v)
		case []any:
			old, _ := dst[k].([]any)
			for _, e := range v {
				eo, isObj := e.(obj)
				found := false
				for _, o := range old {
					if !isObj {
						found = found || fmt.Sprint(o) == fmt.Sprint(e)
					} else if oo, ok := o.(obj); ok && listKey(oo) == listKey(eo) {
						merge(oo, eo)
						found = true
					}
				}
				if !found {
					old = append(old, e)
				}
			}
			dst[k] = old
		default:
			dst[k] = v
		}
	}
}

func listKey(o obj) string {
	for _, k := range []string{"name", "vid", "ip"} {
		if v, ok := o[k]; ok {
			return fmt.Sprint(v)
		}
	}
	return ""
}

// patchInterfaces merges a PATCH body into the running config. Like a
// real server it refuses a bridge port whose bridge does not exist.
// Patched is when the interface config was last written to.
func (d *Device) Patched() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.patched
}

func (d *Device) patchInterfaces(body []byte) error {
	d.patched = time.Now()
	var doc struct {
		Interfaces struct {
			Interface []obj `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return err
	}
	// A device with a stuck dataplane takes the change into its
	// configuration only. What it does stays as it was.
	base := d.ifcfg
	if d.StuckDataplane && d.accepted != nil {
		base = d.accepted
	}
	// Work on a copy, so a refused patch changes nothing.
	raw, _ := json.Marshal(base)
	next := map[string]obj{}
	json.Unmarshal(raw, &next)
	for _, in := range doc.Interfaces.Interface {
		name, _ := in["name"].(string)
		if name == "" {
			return fmt.Errorf("interface without a name")
		}
		if next[name] == nil {
			if in["type"] == nil {
				return fmt.Errorf("new interface %s needs a type", name)
			}
			next[name] = obj{}
		}
		merge(next[name], in)
	}
	for name, c := range next {
		bp, ok := c["infix-interfaces:bridge-port"].(obj)
		if !ok {
			continue
		}
		for _, fam := range []string{"ietf-ip:ipv4", "ietf-ip:ipv6"} {
			if f, _ := c[fam].(obj); f != nil {
				if a, _ := f["address"].([]any); len(a) > 0 {
					return fmt.Errorf("%s: a bridge port cannot have an IP address", name)
				}
			}
		}
		br, _ := bp["bridge"].(string)
		if t, _ := next[br]["type"].(string); !strings.HasSuffix(t, ":bridge") {
			return fmt.Errorf("%s: bridge %q does not exist", name, br)
		}
	}
	if d.StuckDataplane {
		d.accepted = next
		return nil
	}
	d.ifcfg = next
	return nil
}

// hardwareConfig is the radios as they are in the config. A country
// code that is not set is not there, like any default.
func (d *Device) hardwareConfig() obj {
	if len(d.radios) == 0 {
		return nil
	}
	var comps []obj
	for _, name := range slices.Sorted(maps.Keys(d.radios)) {
		c := obj{"name": name, "class": "infix-hardware:wifi"}
		if b := d.radios[name].band; b != "" {
			c["infix-hardware:wifi-radio"] = obj{"band": b}
		}
		comps = append(comps, c)
	}
	hw := obj{"component": comps}
	if d.Country != "" && d.Country != "00" {
		hw["infix-hardware:wifi"] = obj{"country-code": d.Country}
	}
	return hw
}

// patchRunning merges a PATCH of the whole running datastore: the
// interfaces, the keystore and the radios, all or nothing. Like Infix
// it refuses a wifi interface that its radio cannot carry.
func (d *Device) patchRunning(body []byte) error {
	var doc struct {
		Interfaces json.RawMessage `json:"ietf-interfaces:interfaces"`
		Keystore   struct {
			Keys struct {
				Key []obj `json:"symmetric-key"`
			} `json:"symmetric-keys"`
		} `json:"ietf-keystore:keystore"`
		Hardware struct {
			Component []struct {
				Name  string `json:"name"`
				Class string `json:"class"`
				Radio *struct {
					Band string `json:"band"`
				} `json:"infix-hardware:wifi-radio"`
			} `json:"component"`
		} `json:"ietf-hardware:hardware"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return err
	}
	keys := maps.Clone(d.keys)
	if keys == nil {
		keys = map[string]obj{}
	}
	for _, k := range doc.Keystore.Keys.Key {
		name, _ := k["name"].(string)
		if name == "" || k["cleartext-symmetric-key"] == nil || k["key-format"] == nil {
			return fmt.Errorf("a symmetric key needs a name, a format and the key")
		}
		keys[name] = k
	}
	bands := map[string]string{}
	for name, r := range d.radios {
		bands[name] = r.band
	}
	for _, c := range doc.Hardware.Component {
		r := d.radios[c.Name]
		if r == nil {
			return fmt.Errorf("no hardware component %q", c.Name)
		}
		if c.Class != "infix-hardware:wifi" {
			return fmt.Errorf("%s: a radio needs the class infix-hardware:wifi", c.Name)
		}
		if c.Radio != nil && c.Radio.Band != "" {
			if !slices.Contains(r.bands, c.Radio.Band) {
				return fmt.Errorf("%s cannot do %s", c.Name, c.Radio.Band)
			}
			bands[c.Name] = c.Radio.Band
		}
	}

	old, accepted := d.ifcfg, d.accepted
	if doc.Interfaces != nil {
		raw, _ := json.Marshal(obj{"ietf-interfaces:interfaces": doc.Interfaces})
		if err := d.patchInterfaces(raw); err != nil {
			return err
		}
	}
	next := d.ifcfg
	if d.StuckDataplane {
		next = d.accepted
	}
	if err := wifiCheck(next, bands, keys, d.Country); err != nil {
		d.ifcfg, d.accepted = old, accepted
		return err
	}
	d.keys = keys
	for name, b := range bands {
		d.radios[name].band = b
	}
	return nil
}

// wifiCheck is the rules of the Infix wifi model that a plan can break.
func wifiCheck(ifs map[string]obj, bands map[string]string, keys map[string]obj, country string) error {
	aps, others := map[string]bool{}, map[string]bool{}
	for name, c := range ifs {
		w, _ := c["infix-interfaces:wifi"].(obj)
		if w == nil {
			continue
		}
		if t, _ := c["type"].(string); t != "infix-if-type:wifi" {
			return fmt.Errorf("%s: only a wifi interface has wifi settings", name)
		}
		radio, _ := w["radio"].(string)
		band, ok := bands[radio]
		if !ok {
			return fmt.Errorf("%s: A Wi-Fi interface must reference a radio", name)
		}
		ap, _ := w["access-point"].(obj)
		if ap == nil {
			others[radio] = true
			continue
		}
		aps[radio] = true
		if band == "" {
			return fmt.Errorf("%s: the radio of an access point needs a band", name)
		}
		if country == "" || country == "00" {
			return fmt.Errorf("%s: an access point needs a country code", name)
		}
		if ssid, _ := ap["ssid"].(string); ssid == "" {
			return fmt.Errorf("%s: an access point needs an SSID", name)
		}
		sec, _ := ap["security"].(obj)
		mode, _ := sec["mode"].(string)
		if mode != "open" {
			secret, _ := sec["secret"].(string)
			if keys[secret] == nil {
				return fmt.Errorf("%s: no symmetric key %q in the keystore", name, secret)
			}
		} else if roam, _ := ap["roaming"].(obj); roam["dot11r"] != nil {
			return fmt.Errorf("%s: 802.11r needs a secured network", name)
		}
	}
	for radio := range aps {
		if others[radio] {
			return fmt.Errorf("%s cannot have an access point and a station or a mesh point", radio)
		}
	}
	return nil
}

func (d *Device) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/.well-known/host-meta" {
		w.Header().Set("Content-Type", "application/xrd+xml")
		fmt.Fprint(w, `<XRD xmlns='http://docs.oasis-open.org/ns/xri/xrd-1.0'><Link rel='restconf' href='/restconf'/></XRD>`)
		return
	}
	pass := Pass
	if d.Password != "" {
		pass = d.Password
	}
	if u, p, ok := r.BasicAuth(); !ok || u != User || p != pass {
		fail(w, http.StatusUnauthorized, "access-denied", "bad credentials")
		return
	}
	d.mu.Lock()
	down := time.Now().Before(d.sw.downUntil)
	d.mu.Unlock()
	if down {
		// Restarting. A real device would not answer at all.
		fail(w, http.StatusServiceUnavailable, "operation-failed", "restarting")
		return
	}
	// A stream stays open, so it is served without the lock that a
	// request is otherwise handled under.
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/ietf-subscribed-notifications:establish-subscription":
		d.subscribe(w, r)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/ietf-subscribed-notifications:delete-subscription":
		d.unsubscribe(w, r)
		return
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/streams/subscribed/"):
		d.stream(w, r)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if br, ok := strings.CutPrefix(r.URL.Path, "/restconf/data/ietf-interfaces:interfaces/interface="); ok && r.Method == http.MethodPost {
		br, ok = strings.CutSuffix(br, "/infix-interfaces:bridge/get-forwarding-database")
		if t, _ := d.ifcfg[br]["type"].(string); !ok || !strings.HasSuffix(t, ":bridge") {
			fail(w, http.StatusNotFound, "invalid-value", "no such action")
			return
		}
		w.Header().Set("Content-Type", "application/yang-data+json")
		json.NewEncoder(w).Encode(obj{"infix-interfaces:output": obj{"entry": d.fdb(br)}})
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/infix-system:install-bundle":
		var in struct {
			Input struct {
				URL      string `json:"url"`
				Uploaded []any  `json:"uploaded"`
			} `json:"infix-system:input"`
		}
		uploaded := json.NewDecoder(r.Body).Decode(&in) == nil && in.Input.Uploaded != nil && !d.NoUpload
		if in.Input.URL == "" && !uploaded {
			fail(w, http.StatusBadRequest, "invalid-value", "Input validation failed")
			return
		}
		if d.sw.operation != "idle" {
			fail(w, http.StatusConflict, "in-use", "an installation is in progress")
			return
		}
		if !uploaded {
			go d.install(nil, in.Input.URL)
		} else if d.sw.upload == nil {
			fail(w, http.StatusInternalServerError, "operation-failed", sysrepoFailed("No uploaded bundle, send it with upload-bundle first"))
			return
		} else {
			go d.install(d.sw.upload, "")
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/infix-system:upload-bundle":
		d.uploadPiece(w, r)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/infix-system:set-boot-order":
		var in struct {
			Input struct {
				Order []string `json:"boot-order"`
			} `json:"infix-system:input"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Input.Order) == 0 {
			fail(w, http.StatusBadRequest, "invalid-value", "Input validation failed")
			return
		}
		d.sw.bootOrder = in.Input.Order
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/restconf/operations/ietf-system:system-restart":
		if d.DropRestarts > 0 {
			d.DropRestarts--
			fail(w, http.StatusServiceUnavailable, "operation-failed", "request lost")
			return
		}
		d.restart()
		w.WriteHeader(http.StatusNoContent)
		return
	}

	const ifPath = "/restconf/data/ietf-interfaces:interfaces"
	running := func() obj {
		cfg := obj{"ietf-interfaces:interfaces": obj{"interface": d.config()}}
		if d.accepted != nil {
			cfg = obj{"ietf-interfaces:interfaces": obj{"interface": configOf(d.accepted)}}
		}
		if len(d.shelf) > 0 {
			cfg["ietf-alarms:alarms"] = obj{"control": obj{"alarm-shelving": obj{"shelf": d.shelf}}}
		}
		if hw := d.hardwareConfig(); hw != nil {
			cfg["ietf-hardware:hardware"] = hw
		}
		if len(d.keys) > 0 {
			var keys []obj
			for _, name := range slices.Sorted(maps.Keys(d.keys)) {
				keys = append(keys, d.keys[name])
			}
			cfg["ietf-keystore:keystore"] = obj{"symmetric-keys": obj{"symmetric-key": keys}}
		}
		return cfg
	}
	w.Header().Set("Content-Type", "application/yang-data+json")
	// One shelf, by name, in the running config. On a device without
	// NMDA it is read from /data.
	const shelves = "/ietf-alarms:alarms/control/alarm-shelving/shelf="
	shelfName, isShelf := strings.CutPrefix(r.URL.Path, "/restconf/data"+shelves)
	if !isShelf && !d.NoNMDA && r.Method == http.MethodGet {
		shelfName, isShelf = strings.CutPrefix(r.URL.Path, "/restconf/ds/ietf-datastores:running"+shelves)
	}
	if isShelf {
		at := slices.IndexFunc(d.shelf, func(s any) bool { return s.(obj)["name"] == shelfName })
		switch r.Method {
		case http.MethodGet:
			if at < 0 {
				fail(w, http.StatusNotFound, "invalid-value", "no such shelf")
				return
			}
			json.NewEncoder(w).Encode(obj{"ietf-alarms:shelf": []any{d.shelf[at]}})
			return
		case http.MethodPut:
			var in struct {
				Shelf []obj `json:"ietf-alarms:shelf"`
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Shelf) != 1 || in.Shelf[0]["name"] != shelfName {
				fail(w, http.StatusBadRequest, "invalid-value", "not that shelf")
				return
			}
			if at < 0 {
				d.shelf = append(d.shelf, in.Shelf[0])
			} else {
				d.shelf[at] = in.Shelf[0]
			}
		case http.MethodDelete:
			if at < 0 {
				fail(w, http.StatusNotFound, "invalid-value", "no such shelf")
				return
			}
			d.shelf = slices.Delete(d.shelf, at, at+1)
		default:
			fail(w, http.StatusMethodNotAllowed, "operation-not-supported", "cannot do that to a shelf")
			return
		}
		d.tell("/ietf-alarms:alarms/control/alarm-shelving", true)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == ifPath:
		if d.OnWrite != nil {
			d.OnWrite()
		}
		body, _ := io.ReadAll(r.Body)
		if err := d.patchInterfaces(body); err != nil {
			fail(w, http.StatusBadRequest, "invalid-value", err.Error())
			return
		}
		d.tell("/ietf-interfaces:interfaces/interface", true)
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodGet && r.URL.Path == ifPath && r.URL.Query().Get("content") == "config":
		cfg := running()
		if !d.NoNMDA {
			// Like Infix, an NMDA server answers /data from the
			// operational view, where every port with link has a
			// link-local address nobody configured.
			raw, _ := json.Marshal(cfg)
			json.Unmarshal(raw, &cfg)
			for _, i := range cfg["ietf-interfaces:interfaces"].(obj)["interface"].([]any) {
				i := i.(obj)
				if name, _ := i["name"].(string); d.peers[name].dev != nil {
					merge(i, obj{"ietf-ip:ipv6": obj{"address": []any{obj{"ip": "fe80::1", "prefix-length": 64}}}})
				}
			}
		}
		json.NewEncoder(w).Encode(cfg)
		return
	case r.Method == http.MethodGet && !d.NoNMDA &&
		(r.URL.Path == "/restconf/ds/ietf-datastores:running" || r.URL.Path == "/restconf/ds/ietf-datastores:running/ietf-interfaces:interfaces"):
		json.NewEncoder(w).Encode(running())
		return
	case r.Method == http.MethodGet && r.URL.Path == "/restconf/ds/ietf-datastores:startup" && !d.NoNMDA:
		// Startup is what was last saved, not what runs now.
		if d.startup != nil {
			w.Write(d.startup)
		} else {
			w.Write(d.boot)
		}
		return
	case r.Method == http.MethodPatch && r.URL.Path == "/restconf/ds/ietf-datastores:running" && !d.NoNMDA:
		if d.OnWrite != nil {
			d.OnWrite()
		}
		body, _ := io.ReadAll(r.Body)
		if err := d.patchRunning(body); err != nil {
			fail(w, http.StatusBadRequest, "invalid-value", err.Error())
			return
		}
		d.tell("/ietf-interfaces:interfaces/interface", true)
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPut && r.URL.Path == "/restconf/ds/ietf-datastores:startup" && !d.NoNMDA:
		d.startup, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodPut && r.URL.Path == "/restconf/ds/ietf-datastores:running" && !d.NoNMDA:
		// Running is replaced as a whole. Only the interfaces are kept,
		// they are all the fake device has in its config.
		var in struct {
			Interfaces struct {
				Interface []obj `json:"interface"`
			} `json:"ietf-interfaces:interfaces"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(w, http.StatusBadRequest, "malformed-message", err.Error())
			return
		}
		d.ifcfg, d.accepted = map[string]obj{}, nil
		for _, i := range in.Interfaces.Interface {
			if name, _ := i["name"].(string); name != "" {
				d.ifcfg[name] = i
			}
		}
		d.puts = append(d.puts, time.Now())
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, ifPath+"/interface="):
		// Only what the tool deletes: one address of one interface,
		// .../interface=NAME/ietf-ip:ipv4/address=IP.
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, ifPath+"/interface="), "/")
		if len(parts) != 3 || !strings.HasPrefix(parts[2], "address=") {
			fail(w, http.StatusMethodNotAllowed, "operation-not-supported", "cannot delete that")
			return
		}
		fam, _ := d.ifcfg[parts[0]][parts[1]].(obj)
		list, _ := fam["address"].([]any)
		for i, a := range list {
			if a.(obj)["ip"] == strings.TrimPrefix(parts[2], "address=") {
				fam["address"] = append(list[:i:i], list[i+1:]...)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		fail(w, http.StatusNotFound, "invalid-value", "no such address")
		return
	case r.Method != http.MethodGet:
		fail(w, http.StatusMethodNotAllowed, "operation-not-supported", "read only")
		return
	}

	var node string
	switch {
	case strings.HasPrefix(r.URL.Path, "/restconf/ds/ietf-datastores:operational/") && !d.NoNMDA:
		node = strings.TrimPrefix(r.URL.Path, "/restconf/ds/ietf-datastores:operational/")
	case strings.HasPrefix(r.URL.Path, "/restconf/data/"):
		node = strings.TrimPrefix(r.URL.Path, "/restconf/data/")
	default:
		fail(w, http.StatusNotFound, "invalid-value", "no such resource")
		return
	}
	data, ok := d.oper(node)
	if !ok {
		fail(w, http.StatusNotFound, "invalid-value", "no such node")
		return
	}
	w.Header().Set("Content-Type", "application/yang-data+json")
	json.NewEncoder(w).Encode(obj{node: data})
}

func fail(w http.ResponseWriter, status int, tag, msg string) {
	w.Header().Set("Content-Type", "application/yang-data+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(obj{"ietf-restconf:errors": obj{"error": []obj{{
		"error-type": "application", "error-tag": tag, "error-message": msg,
	}}}})
}
