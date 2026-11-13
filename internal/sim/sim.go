// Package sim runs fake RESTCONF devices on localhost. It backs the tests
// and the -sim flag, so the tool can be tried without hardware.
package sim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

const (
	User = "admin"
	Pass = "admin"
)

type Network struct {
	Devices []*Device
}

type Device struct {
	Name  string
	Ports []string
	// NoNMDA makes the device answer 404 on /ds, like a server with
	// RFC 8040 only.
	NoNMDA bool
	// Modules overrides the YANG module list.
	Modules []string

	index int
	peers map[string]peer
	srv   *httptest.Server
}

type peer struct {
	dev  *Device
	port string
}

func New() *Network { return &Network{} }

// Add creates a device with ports e1..eN.
func (n *Network) Add(name string, ports int) *Device {
	d := &Device{Name: name, index: len(n.Devices) + 1, peers: map[string]peer{}}
	for i := 1; i <= ports; i++ {
		d.Ports = append(d.Ports, fmt.Sprintf("e%d", i))
	}
	n.Devices = append(n.Devices, d)
	return d
}

// Link connects port ap on a to port bp on b.
func (n *Network) Link(a *Device, ap string, b *Device, bp string) {
	a.peers[ap] = peer{b, bp}
	b.peers[bp] = peer{a, ap}
}

func (n *Network) Start() {
	for _, d := range n.Devices {
		d.srv = httptest.NewTLSServer(d)
	}
}

func (n *Network) Close() {
	for _, d := range n.Devices {
		if d.srv != nil {
			d.srv.Close()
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
		"ieee802-dot1ab-lldp", "infix-interfaces", "infix-if-bridge",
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
	case "ietf-system:system":
		return obj{"hostname": d.Name}, true

	case "ietf-yang-library:yang-library":
		var mods []obj
		for _, m := range d.modules() {
			mods = append(mods, obj{"name": m, "revision": "2026-01-01"})
		}
		return obj{"module-set": []obj{{"name": "complete", "module": mods}}}, true

	case "ietf-interfaces:interfaces":
		ifs := []obj{{"name": "lo", "type": "infix-if-type:loopback", "oper-status": "up"}}
		for i, p := range d.Ports {
			st := "down"
			if _, ok := d.peers[p]; ok {
				st = "up"
			}
			ifs = append(ifs, obj{
				"name":         p,
				"type":         "infix-if-type:ethernet",
				"oper-status":  st,
				"phys-address": d.portMAC(i + 1),
			})
		}
		return obj{"interface": ifs}, true

	case "ietf-hardware:hardware":
		if !has("ietf-hardware") {
			return nil, false
		}
		return obj{"component": []obj{{
			"name":                        "mainboard",
			"class":                       "iana-hardware:chassis",
			"mfg-name":                    "Simulated",
			"model-name":                  fmt.Sprintf("sim-%dp", len(d.Ports)),
			"serial-num":                  fmt.Sprintf("SIM%04d", d.index),
			"infix-hardware:phys-address": d.chassisMAC(),
		}}}, true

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
				remote["management-address"] = []obj{{"address-subtype": "ipv4", "address": pe.dev.Address()}}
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

func (d *Device) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/.well-known/host-meta" {
		w.Header().Set("Content-Type", "application/xrd+xml")
		fmt.Fprint(w, `<XRD xmlns='http://docs.oasis-open.org/ns/xri/xrd-1.0'><Link rel='restconf' href='/restconf'/></XRD>`)
		return
	}
	if u, p, ok := r.BasicAuth(); !ok || u != User || p != Pass {
		fail(w, http.StatusUnauthorized, "access-denied", "bad credentials")
		return
	}
	if r.Method != http.MethodGet {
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
