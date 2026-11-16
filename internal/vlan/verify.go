package vlan

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
)

// A device can take a change into its configuration and then fail to
// put it into effect. RESTCONF still answers that all went well. So a
// change is not called applied until it shows in operational state.

// VerifyWait is how long a change may take to show. A variable, so the
// tests do not have to sit it out.
var VerifyWait = 8 * time.Second

// notInEffect is what a change that was accepted but did not happen is
// reported as.
func notInEffect(what string) error {
	return fmt.Errorf("the switch took the configuration but did not put it into effect: %s. "+
		"Its configuration and what it does now differ. The log on the switch says why", what)
}

type operBridges struct {
	Interfaces struct {
		Interface []struct {
			Name   string `json:"name"`
			Bridge struct {
				VLANs struct {
					VLAN []infixVLAN `json:"vlan"`
				} `json:"vlans"`
				// STP is only there while spanning tree runs.
				STP map[string]any `json:"stp"`
			} `json:"infix-interfaces:bridge"`
		} `json:"interface"`
	} `json:"ietf-interfaces:interfaces"`
}

// until asks check again and again until it says the change is in
// effect, and gives its last complaint when the time is up.
func until(ctx context.Context, c *restconf.Client, check func(*operBridges) string) error {
	deadline := time.Now().Add(VerifyWait)
	for {
		var oper operBridges
		missing := "its state could not be read"
		if err := c.GetOper(ctx, "ietf-interfaces:interfaces", &oper); err == nil {
			if missing = check(&oper); missing == "" {
				return nil
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return notInEffect(missing)
		}
		time.Sleep(VerifyWait / 16)
	}
}

// verifyInfix checks that the ports of the plan are in the VLAN in the
// operational state of the bridge, and that spanning tree runs on it
// when the VLAN has a loop in it. That last one matters most: a loop
// without spanning tree takes the network down.
func verifyInfix(ctx context.Context, c *restconf.Client, dp *DevicePlan, vid int) error {
	return until(ctx, c, func(oper *operBridges) string {
		var have infixVLAN
		running := false
		for _, i := range oper.Interfaces.Interface {
			if i.Name != dp.Bridge {
				continue
			}
			running = i.Bridge.STP != nil
			for _, v := range i.Bridge.VLANs.VLAN {
				if v.VID == vid {
					have = v
				}
			}
		}
		for _, p := range dp.Untagged {
			if !slices.Contains(have.Untagged, p) {
				return fmt.Sprintf("%s is not an access port in VLAN %d", p, vid)
			}
		}
		for _, p := range dp.Tagged {
			if !slices.Contains(have.Tagged, p) {
				return fmt.Sprintf("%s does not carry VLAN %d", p, vid)
			}
		}
		if dp.Loop && !running {
			return fmt.Sprintf("spanning tree is not running on %s, and the VLAN has a loop in it", dp.Bridge)
		}
		return ""
	})
}

// Verify checks that the VLAN interface of the plan exists.
func (p *L3Plan) Verify(ctx context.Context, c *restconf.Client) error {
	return until(ctx, c, func(oper *operBridges) string {
		for _, i := range oper.Interfaces.Interface {
			if i.Name == p.Interface {
				return ""
			}
		}
		return fmt.Sprintf("there is no interface %s", p.Interface)
	})
}
