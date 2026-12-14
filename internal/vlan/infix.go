package vlan

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/mattiaswal/koll/internal/restconf"
)

type infixVLAN struct {
	VID      int      `json:"vid"`
	Untagged []string `json:"untagged,omitempty"`
	Tagged   []string `json:"tagged,omitempty"`
}

type infixIf struct {
	Name   string `json:"name"`
	Type   string `json:"type,omitempty"`
	Bridge *struct {
		VLANs *struct {
			VLAN []infixVLAN `json:"vlan,omitempty"`
		} `json:"vlans,omitempty"`
		// STP is there when the bridge runs spanning tree.
		STP *struct{} `json:"stp,omitempty"`
	} `json:"infix-interfaces:bridge,omitempty"`
	Port *struct {
		Bridge string `json:"bridge,omitempty"`
		PVID   int    `json:"pvid,omitempty"`
	} `json:"infix-interfaces:bridge-port,omitempty"`
	IPv4 *struct {
		Address []json.RawMessage `json:"address,omitempty"`
	} `json:"ietf-ip:ipv4,omitempty"`
	IPv6 *struct {
		Address []json.RawMessage `json:"address,omitempty"`
	} `json:"ietf-ip:ipv6,omitempty"`
}

func (i *infixIf) bridge() string {
	if i == nil || i.Port == nil {
		return ""
	}
	return i.Port.Bridge
}

func (i *infixIf) hasIP() bool {
	return i != nil && ((i.IPv4 != nil && len(i.IPv4.Address) > 0) || (i.IPv6 != nil && len(i.IPv6.Address) > 0))
}

func isBridge(typ string) bool {
	return typ == "bridge" || strings.HasSuffix(typ, ":bridge")
}

// planInfix reads the interface config of an Infix switch and fills in
// dp with the merge that puts the hop's ports in the VLAN. Infix keeps
// VLANs on a bridge interface, as lists of tagged and untagged ports,
// and each port names its bridge.
func planInfix(ctx context.Context, c *restconf.Client, dp *DevicePlan, vid int, fresh map[string]string) error {
	var cfg struct {
		Interfaces struct {
			Interface []*infixIf `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if err := c.GetConfig(ctx, "ietf-interfaces:interfaces", &cfg); err != nil && !restconf.IsNotFound(err) {
		return fmt.Errorf("read config: %w", err)
	}
	ifs := map[string]*infixIf{}
	var bridges []string
	for _, i := range cfg.Interfaces.Interface {
		ifs[i.Name] = i
		if isBridge(i.Type) {
			bridges = append(bridges, i.Name)
		}
	}
	sort.Strings(bridges)

	ports := append(append([]string{}, dp.Untagged...), dp.Tagged...)

	// The bridge is the one the ports are in already. With no port in
	// a bridge, the switch's first bridge is used, or br0 is created.
	br := ""
	for _, p := range ports {
		b := ifs[p].bridge()
		if b == "" {
			continue
		}
		if br != "" && b != br {
			return fmt.Errorf("the ports are in different bridges, %s and %s", br, b)
		}
		br = b
	}
	create := false
	if br == "" {
		if len(bridges) > 0 {
			br = bridges[0]
		} else {
			br, create = "br0", true
		}
	}
	dp.Bridge = br
	if create {
		dp.Changes = append(dp.Changes, "create bridge "+br)
	}

	var existing []infixVLAN
	filtering := false
	if b := ifs[br]; b != nil && b.Bridge != nil && b.Bridge.VLANs != nil {
		filtering = true
		existing = b.Bridge.VLANs.VLAN
	}
	var cur infixVLAN
	for _, v := range existing {
		if v.VID == vid {
			cur = v
		}
	}

	var patch []any
	add := infixVLAN{VID: vid}
	for _, p := range ports {
		access := slices.Contains(dp.Untagged, p)
		port := map[string]any{}

		if ifs[p].bridge() == "" {
			if ifs[p].hasIP() {
				return fmt.Errorf("%s has an IP address and cannot be a bridge port", p)
			}
			port["bridge"] = br
			dp.Changes = append(dp.Changes, fmt.Sprintf("add %s to %s", p, br))
		}

		if access {
			if slices.Contains(cur.Tagged, p) {
				return fmt.Errorf("%s is tagged in VLAN %d already and cannot also be untagged", p, vid)
			}
			for _, v := range existing {
				if v.VID != vid && slices.Contains(v.Untagged, p) {
					return fmt.Errorf("%s is an access port in VLAN %d already", p, v.VID)
				}
			}
			if !slices.Contains(cur.Untagged, p) {
				add.Untagged = append(add.Untagged, p)
			}
			if ifs[p] == nil || ifs[p].Port == nil || ifs[p].Port.PVID != vid {
				port["pvid"] = vid
			}
			if !slices.Contains(cur.Untagged, p) || port["pvid"] != nil {
				dp.Changes = append(dp.Changes, fmt.Sprintf("%s: access port in VLAN %d", p, vid))
			}
		} else {
			if slices.Contains(cur.Untagged, p) {
				return fmt.Errorf("%s is untagged in VLAN %d already and cannot also be tagged", p, vid)
			}
			if !slices.Contains(cur.Tagged, p) {
				add.Tagged = append(add.Tagged, p)
				dp.Changes = append(dp.Changes, fmt.Sprintf("%s: carries VLAN %d tagged", p, vid))
			}
		}

		if len(port) > 0 {
			entry := map[string]any{"name": p, "infix-interfaces:bridge-port": port}
			if t := fresh[p]; t != "" {
				entry["type"] = t
			} else if ifs[p] == nil {
				entry["type"] = "infix-if-type:ethernet"
			}
			patch = append(patch, entry)
		}
	}

	bridge := map[string]any{}
	if len(add.Untagged)+len(add.Tagged) > 0 {
		bridge["vlans"] = map[string]any{"vlan": []infixVLAN{add}}
	}
	// With redundant links the VLAN is a loop, which only spanning
	// tree keeps from being one. An Infix bridge does not run it
	// unless it is told to.
	if dp.Loop && (ifs[br] == nil || ifs[br].Bridge == nil || ifs[br].Bridge.STP == nil) {
		// Whether the switch can do this on a bridge that already has
		// VLANs depends on its software. Older Infix could not. It is
		// not guessed at here: after the change is written, the
		// switch is asked whether spanning tree is running.
		bridge["stp"] = map[string]any{}
		dp.Changes = append(dp.Changes, fmt.Sprintf("turn on spanning tree on %s, the VLAN has more than one way to go", br))
		if !create {
			dp.Warnings = append(dp.Warnings, fmt.Sprintf(
				"Turning spanning tree on makes the ports of %s stop forwarding for a moment while it works out which of them to use.", br))
		}
	}
	if len(bridge) > 0 {
		entry := map[string]any{
			"name":                    br,
			"infix-interfaces:bridge": bridge,
		}
		if create {
			entry["type"] = "infix-if-type:bridge"
		}
		// The bridge goes first, so the ports refer to something that
		// exists on a server that checks as it reads.
		patch = append([]any{entry}, patch...)
	}

	if !filtering && !create && len(patch) > 0 {
		// Untagged traffic stops on the ports that are not in the plan,
		// which get no VLAN, and on the ports the plan makes tagged.
		// The bridge is in no VLAN either, so an address on it stops
		// answering. All of that is said, whether or not there are
		// other ports, since the uplink is often one the plan tags.
		stops := slices.Clone(dp.Tagged)
		for _, i := range cfg.Interfaces.Interface {
			if i.bridge() == br && !slices.Contains(ports, i.Name) {
				stops = append(stops, i.Name)
			}
		}
		sort.Strings(stops)
		on := ""
		if len(stops) > 0 {
			on = " on " + strings.Join(stops, ", ")
		}
		dp.FilterOn = true
		dp.Warnings = append(dp.Warnings, fmt.Sprintf(
			"%s does not filter on VLAN today. This change turns it on. Untagged traffic then stops%s, and %s itself is in no VLAN, so an address on it stops answering. If you reach the switch that way you lose contact.",
			br, on, br))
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
	dp.path, dp.patch = "/data/ietf-interfaces:interfaces", raw
	return nil
}
