package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
)

// addressRequest adds or removes one IP address on one interface.
type addressRequest struct {
	Node    string `json:"node"`
	Port    string `json:"port"`
	Address string `json:"address"` // with prefix length, 10.0.0.5/24
	Remove  bool   `json:"remove"`
	Save    bool   `json:"save"`
	// Confirm has to be set to apply a change the plan marks as
	// dangerous.
	Confirm bool `json:"confirm"`
}

// AddressPlan is what the change means, for the user to read before it
// is applied.
type AddressPlan struct {
	Label    string   `json:"label"`
	Changes  []string `json:"changes"`
	Warnings []string `json:"warnings,omitempty"`
	Error    string   `json:"error,omitempty"`
	// Dangerous is set when the change can cut the tool off from the
	// device.
	Dangerous bool `json:"dangerous,omitempty"`

	prefix netip.Prefix
}

// hostOf is the host part of a device address as an IP, if it is one.
func hostOf(address string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(hostPart(address))
	return ip.Unmap(), err == nil
}

// planAddress reads the device again and works out what the request
// means and whether it can be done. Nothing is written.
func (s *Server) planAddress(ctx context.Context, req addressRequest) (*AddressPlan, project.Device, error) {
	d, ok := s.proj().Device(req.Node)
	if !ok {
		return nil, d, fmt.Errorf("no device %s", req.Node)
	}
	pfx, err := netip.ParsePrefix(strings.TrimSpace(req.Address))
	if err != nil {
		return nil, d, fmt.Errorf("%q is not an address with a prefix length, such as 10.0.0.5/24", req.Address)
	}
	ip := pfx.Addr()
	switch {
	case req.Remove:
		// Whatever is in the config may be taken out of it.
	case ip.IsMulticast() || ip.IsUnspecified() || ip.IsLoopback() && req.Port != "lo":
		return nil, d, fmt.Errorf("%s cannot be the address of an interface", ip)
	case ip.Is4() && pfx.Bits() < 31 && ip == pfx.Masked().Addr():
		return nil, d, fmt.Errorf("%s is the network address of %s, not a host in it", ip, pfx.Masked())
	case ip.Is4() && pfx.Bits() < 31 && ip == broadcast(pfx):
		return nil, d, fmt.Errorf("%s is the broadcast address of %s, not a host in it", ip, pfx.Masked())
	}

	// Decide on what the device has now, not on what it had when the
	// map was last drawn.
	s.probe(ctx, d)
	s.mu.Lock()
	probes := map[string]probe{}
	for id, p := range s.probes {
		probes[id] = p
	}
	s.mu.Unlock()
	info := probes[d.ID].info
	if info == nil {
		return nil, d, fmt.Errorf("the device cannot be read: %s", probes[d.ID].err)
	}
	p := &AddressPlan{Label: labelOf(d, info), Changes: []string{}, prefix: pfx}
	var bridge string
	var configuredOn []string
	found := false
	for _, i := range info.Interfaces {
		if i.Name == req.Port {
			found, bridge, configuredOn = true, i.Bridge, i.Configured
		}
	}
	if !found {
		return nil, d, fmt.Errorf("%s has no interface %q", p.Label, req.Port)
	}

	inConfig := false
	var has netip.Prefix // the address as it is configured, with its prefix length
	for _, a := range configuredOn {
		if h, err := netip.ParsePrefix(a); err == nil && h.Addr() == ip {
			inConfig, has = true, h
		}
	}

	if req.Remove {
		if !inConfig {
			p.Error = fmt.Sprintf("%s is not set in the configuration of %s. An address the device got from DHCP or by itself cannot be removed here.", ip, req.Port)
			return p, d, nil
		}
		p.Changes = append(p.Changes, fmt.Sprintf("remove %s from %s", pfx, req.Port))
		if mgmt, ok := hostOf(d.Address); ok && mgmt == ip {
			p.Dangerous = true
			p.Warnings = append(p.Warnings, fmt.Sprintf(
				"%s is the address this tool reaches %s on. Removing it cuts the tool off from the device, and the device then has to be added again on another address.", ip, p.Label))
		}
		return p, d, nil
	}

	if inConfig && has.Bits() != pfx.Bits() {
		// The same address in a network of another size is another
		// setting, not one that is there already.
		p.Error = fmt.Sprintf("%s is set on %s already, as %s. Remove it first to give it another prefix length.", ip, req.Port, has)
		return p, d, nil
	}
	if inConfig {
		return p, d, nil // nothing to do
	}
	if bridge != "" {
		p.Error = fmt.Sprintf("%s is a port in bridge %s. A bridge port cannot have an address, put it on the bridge or on a VLAN interface.", req.Port, bridge)
		return p, d, nil
	}
	// Every address in the network, in a fixed order so the same
	// request always gets the same answer.
	type used struct {
		dev, name, port string
		pfx             netip.Prefix
	}
	var all []used
	for _, od := range s.proj().Devices() {
		other := probes[od.ID]
		if other.info == nil {
			continue
		}
		for _, i := range other.info.Interfaces {
			for _, a := range i.Addresses {
				if o, err := netip.ParsePrefix(a); err == nil && !o.Addr().IsLinkLocalUnicast() {
					all = append(all, used{od.ID, other.info.Hostname, i.Name, o})
				}
			}
		}
	}
	// The same address anywhere else cannot work. That is the clearest
	// thing to say, so it is looked for first.
	for _, u := range all {
		if u.pfx.Addr() == ip && (u.dev != d.ID || u.port != req.Port) {
			p.Error = fmt.Sprintf("%s is already used by %s on %s", ip, u.name, u.port)
			return p, d, nil
		}
	}
	for _, u := range all {
		if u.dev == d.ID && u.port != req.Port && u.pfx.Masked().Overlaps(pfx.Masked()) {
			p.Error = fmt.Sprintf("%s already has %s on %s. Two interfaces of one device cannot be in the same network.", p.Label, u.pfx, u.port)
			return p, d, nil
		}
	}
	for _, u := range all {
		if u.dev != d.ID && u.pfx.Masked().Overlaps(pfx.Masked()) && u.pfx.Bits() != pfx.Bits() {
			p.Warnings = append(p.Warnings, fmt.Sprintf(
				"%s has %s in this range, with another prefix length. Devices in one network should agree on it.", u.name, u.pfx))
			break
		}
	}
	p.Changes = append(p.Changes, fmt.Sprintf("add %s to %s", pfx, req.Port))
	return p, d, nil
}

// broadcast is the last address of an IPv4 network.
func broadcast(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		a[i/8] |= 1 << (7 - i%8)
	}
	return netip.AddrFrom4(a)
}

func (s *Server) decodeAddress(w http.ResponseWriter, r *http.Request) (addressRequest, *AddressPlan, project.Device, bool) {
	var req addressRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return req, nil, project.Device{}, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	p, d, err := s.planAddress(ctx, req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return req, nil, d, false
	}
	return req, p, d, true
}

func (s *Server) previewAddress(w http.ResponseWriter, r *http.Request) {
	if _, p, _, ok := s.decodeAddress(w, r); ok {
		reply(w, p)
	}
}

// applyAddress plans again from what the device has now and writes
// the change.
func (s *Server) applyAddress(w http.ResponseWriter, r *http.Request) {
	req, p, d, ok := s.decodeAddress(w, r)
	if !ok {
		return
	}
	if p.Error != "" {
		fail(w, http.StatusConflict, p.Error)
		return
	}
	if p.Dangerous && !req.Confirm {
		fail(w, http.StatusConflict, "this change can cut the tool off from the device and has to be confirmed")
		return
	}
	res := map[string]any{"plan": p, "applied": false}
	if len(p.Changes) == 0 {
		reply(w, res)
		return
	}
	ctx, cancel := context.WithTimeout(writing(r), 40*time.Second)
	defer cancel()
	c := s.client(d)
	family := "ietf-ip:ipv4"
	if p.prefix.Addr().Is6() {
		family = "ietf-ip:ipv6"
	}
	var err error
	if req.Remove {
		err = c.Delete(ctx, fmt.Sprintf("/data/ietf-interfaces:interfaces/interface=%s/%s/address=%s",
			restconf.EscapeKey(req.Port), family, restconf.EscapeKey(p.prefix.Addr().String())))
	} else {
		err = c.Patch(ctx, "/data/ietf-interfaces:interfaces", map[string]any{
			"ietf-interfaces:interfaces": map[string]any{"interface": []any{map[string]any{
				"name": req.Port,
				family: map[string]any{"address": []any{map[string]any{
					"ip": p.prefix.Addr().String(), "prefix-length": p.prefix.Bits(),
				}}},
			}}},
		})
	}
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	res["applied"] = true
	if req.Save {
		if err := c.CopyDatastore(ctx, "running", "startup"); err != nil {
			res["saveError"] = err.Error()
		} else {
			res["saved"] = true
		}
	}
	s.probe(ctx, d)
	reply(w, res)
}
