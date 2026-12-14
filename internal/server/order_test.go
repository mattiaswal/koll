package server_test

import (
	"testing"
	"time"

	"github.com/mattiaswal/koll/internal/sim"
)

// farFirst checks that every device that was written to since a time
// got its change before the ones nearer this machine. The tool is taken to sit at
// core1, so the demo network is this far away:
//
//	core1 0, core2 and dist1 1, dist2 and access1 2, access2 3
func farFirst(t *testing.T, n *sim.Network, since time.Time, want int) {
	t.Helper()
	dist := map[string]int{"core1": 0, "core2": 1, "dist1": 1, "dist2": 2, "access1": 2, "access2": 3}
	written := 0
	for far, df := range dist {
		if !dev(n, far).Patched().After(since) {
			continue
		}
		written++
		for near, dn := range dist {
			if at := dev(n, near).Patched(); dn < df && at.After(since) && !dev(n, far).Patched().Before(at) {
				t.Errorf("%s was written to at %v, not before %s at %v", far, dev(n, far).Patched(), near, at)
			}
		}
	}
	if written != want {
		t.Errorf("%d devices were written to, want %d", written, want)
	}
}

// A VLAN is written to the switch furthest away first. One that is cut
// off by the change then does not take the ones behind it along before
// they have had theirs.
func TestVLANIsWrittenFarFirst(t *testing.T) {
	s, n, ids := demo(t)
	s.Origin = ids["core1"]
	req := map[string]any{
		"a":   map[string]string{"node": ids["core1"], "port": "e5"},
		"b":   map[string]string{"node": ids["access2"], "port": "e5"},
		"vid": 40,
	}
	post(t, s, "/api/vlan/apply", req, nil, 200)
	farFirst(t, n, time.Time{}, 5)
}

// So is an SSID. The access points are at the far end, and get theirs
// before the switches that carry the VLAN to them.
func TestSSIDIsWrittenFarFirst(t *testing.T) {
	s, n, ids := radios(t)
	s.Origin = ids["core1"]
	req := map[string]any{
		"ssid": "Guest Net", "nodes": []string{ids["access1"], ids["access2"]},
		"bands": []string{"5GHz"}, "passphrase": "correct horse", "vid": 30,
		"uplink": map[string]string{"node": ids["core1"], "port": "e5"},
	}
	post(t, s, "/api/wifi/apply", req, nil, 200)
	farFirst(t, n, time.Time{}, 6)
}

// And a network on a VLAN, whatever order the switches were ticked in.
func TestNetworkIsWrittenFarFirst(t *testing.T) {
	s, n, ids := demo(t)
	s.Origin = ids["core1"]
	post(t, s, "/api/vlan/apply", map[string]any{
		"a":   map[string]string{"node": ids["core1"], "port": "e5"},
		"b":   map[string]string{"node": ids["access2"], "port": "e5"},
		"vid": 40,
	}, nil, 200)
	since := time.Now()
	post(t, s, "/api/network/apply", map[string]any{"vid": 40, "prefix": "10.40.0.0/24", "nodes": []string{ids["core1"], ids["access2"], ids["core2"]}}, nil, 200)
	farFirst(t, n, since, 3)
}
