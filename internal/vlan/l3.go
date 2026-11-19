package vlan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"

	"github.com/mattiaswal/koll/internal/restconf"
)

// L3Plan is the change that puts one switch on the IP network of a
// VLAN. On a VLAN filtering bridge the address does not go on a port or
// on the bridge. It goes on a VLAN interface on top of the bridge, and
// the bridge itself becomes a tagged member of the VLAN so that the
// frames reach that interface.
type L3Plan struct {
	Node      string   `json:"node"`
	Label     string   `json:"label"`
	Bridge    string   `json:"bridge,omitempty"`
	Interface string   `json:"interface,omitempty"`
	Address   string   `json:"address,omitempty"`
	Changes   []string `json:"changes"`
	Error     string   `json:"error,omitempty"`

	path  string
	patch json.RawMessage
}

// Pending reports whether there is anything to write.
func (p *L3Plan) Pending() bool { return p.patch != nil }

// Write applies the plan.
func (p *L3Plan) Write(ctx context.Context, c *restconf.Client) error {
	return c.Patch(ctx, p.path, p.patch)
}

type l3Address struct {
	IP     string `json:"ip"`
	Prefix int    `json:"prefix-length"`
}

type l3If struct {
	Name   string `json:"name"`
	Type   string `json:"type,omitempty"`
	Bridge *struct {
		VLANs *struct {
			VLAN []infixVLAN `json:"vlan,omitempty"`
		} `json:"vlans,omitempty"`
	} `json:"infix-interfaces:bridge,omitempty"`
	VLAN *struct {
		ID    int    `json:"id"`
		Lower string `json:"lower-layer-if"`
	} `json:"infix-interfaces:vlan,omitempty"`
	IPv4 struct {
		Address []l3Address `json:"address"`
	} `json:"ietf-ip:ipv4"`
	IPv6 struct {
		Address []l3Address `json:"address"`
	} `json:"ietf-ip:ipv6"`
}

func (i *l3If) prefixes() []netip.Prefix {
	var out []netip.Prefix
	for _, a := range append(append([]l3Address{}, i.IPv4.Address...), i.IPv6.Address...) {
		if ip, err := netip.ParseAddr(a.IP); err == nil {
			out = append(out, netip.PrefixFrom(ip, a.Prefix))
		}
	}
	return out
}

// PlanL3 reads an Infix switch and fills in p with what it takes to
// give it an address in network on VLAN vid. A switch that has one
// there already keeps it. Otherwise next is asked for a free address,
// and only then, so no address is used up on a switch that fails.
func PlanL3(ctx context.Context, c *restconf.Client, p *L3Plan, vid int, network netip.Prefix, next func() (netip.Addr, error)) error {
	var cfg struct {
		Interfaces struct {
			Interface []*l3If `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if err := c.GetConfig(ctx, "ietf-interfaces:interfaces", &cfg); err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	ifs := map[string]*l3If{}
	for _, i := range cfg.Interfaces.Interface {
		ifs[i.Name] = i
	}

	// The bridge is the one that has the VLAN.
	var member infixVLAN
	for _, i := range cfg.Interfaces.Interface {
		if i.Bridge == nil || i.Bridge.VLANs == nil {
			continue
		}
		for _, v := range i.Bridge.VLANs.VLAN {
			if v.VID != vid {
				continue
			}
			if p.Bridge != "" {
				return fmt.Errorf("VLAN %d is on both %s and %s", vid, p.Bridge, i.Name)
			}
			p.Bridge, member = i.Name, v
		}
	}
	if p.Bridge == "" {
		return fmt.Errorf("VLAN %d is not set up on this switch. Create the VLAN first, so there is something for the address to talk to", vid)
	}
	if slices.Contains(member.Untagged, p.Bridge) {
		return fmt.Errorf("%s is an untagged member of VLAN %d, so the address belongs on %s itself", p.Bridge, vid, p.Bridge)
	}

	// The VLAN interface may be there already, under any name.
	p.Interface = fmt.Sprintf("vlan%d", vid)
	exists := false
	for _, i := range cfg.Interfaces.Interface {
		if i.VLAN != nil && i.VLAN.ID == vid && i.VLAN.Lower == p.Bridge {
			p.Interface, exists = i.Name, true
		}
	}
	if !exists && ifs[p.Interface] != nil {
		return fmt.Errorf("there is an interface %s already, and it is not VLAN %d on %s", p.Interface, vid, p.Bridge)
	}

	var addr netip.Prefix
	for _, i := range cfg.Interfaces.Interface {
		for _, a := range i.prefixes() {
			if !a.Masked().Overlaps(network) {
				continue
			}
			if i.Name != p.Interface {
				return fmt.Errorf("%s has %s already, which is in this network. Two interfaces of one device cannot be in the same network", i.Name, a)
			}
			addr = a
		}
	}

	var patch []any
	if !slices.Contains(member.Tagged, p.Bridge) {
		patch = append(patch, map[string]any{
			"name": p.Bridge,
			"infix-interfaces:bridge": map[string]any{
				"vlans": map[string]any{"vlan": []infixVLAN{{VID: vid, Tagged: []string{p.Bridge}}}},
			},
		})
		p.Changes = append(p.Changes, fmt.Sprintf("%s joins VLAN %d tagged", p.Bridge, vid))
	}
	entry := map[string]any{"name": p.Interface}
	if !exists {
		entry["type"] = "infix-if-type:vlan"
		entry["infix-interfaces:vlan"] = map[string]any{"id": vid, "lower-layer-if": p.Bridge}
		p.Changes = append(p.Changes, fmt.Sprintf("create %s on %s", p.Interface, p.Bridge))
	}
	if addr.IsValid() {
		p.Address = addr.String()
	} else {
		ip, err := next()
		if err != nil {
			return err
		}
		addr = netip.PrefixFrom(ip, network.Bits())
		p.Address = addr.String()
		family := "ietf-ip:ipv4"
		if ip.Is6() {
			family = "ietf-ip:ipv6"
		}
		entry[family] = map[string]any{"address": []l3Address{{IP: ip.String(), Prefix: network.Bits()}}}
		p.Changes = append(p.Changes, fmt.Sprintf("add %s to %s", addr, p.Interface))
	}
	if len(entry) > 1 {
		patch = append(patch, entry)
	}
	if len(patch) == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]any{
		"ietf-interfaces:interfaces": map[string]any{"interface": patch},
	})
	if err != nil {
		return err
	}
	p.path, p.patch = "/data/ietf-interfaces:interfaces", raw
	return nil
}
