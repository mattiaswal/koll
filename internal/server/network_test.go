package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mattiaswal/koll/internal/sim"
)

type netPlan struct {
	Prefix  string
	OK      bool
	Devices []struct {
		Label, Bridge, Interface, Address, Error string
		Changes                                  []string
	}
}

// vlanIf is what a fake switch has configured on an interface.
func vlanIf(d *sim.Device, name string) (id any, lower any, addrs []string) {
	c := d.Config(name)
	v, _ := c["infix-interfaces:vlan"].(map[string]any)
	return v["id"], v["lower-layer-if"], ips(d, name)
}

// A VLAN gets an IP network: every chosen switch gets a VLAN interface
// on its bridge and the next free address.
func TestNetworkOnVLAN(t *testing.T) {
	s, n, ids := lab(t)
	// VLAN 10 from access1 to access2 crosses dist1 and dist2.
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e3", "access2", "e3", 10), nil, 200)
	// Somebody already uses the second address of the network.
	post(t, s, "/api/address/apply", addrReq(ids["core1"], "e6", "10.10.0.2/24", false), nil, 200)

	req := map[string]any{
		"vid": 10, "prefix": "10.10.0.0/24",
		"nodes": []string{ids["access1"], ids["dist1"], ids["dist2"], ids["access2"]},
	}
	var p netPlan
	post(t, s, "/api/network/plan", req, &p, 200)
	if !p.OK || p.Prefix != "10.10.0.0/24" || len(p.Devices) != 4 {
		t.Fatalf("plan: %+v", p)
	}
	want := []string{"10.10.0.1/24", "10.10.0.3/24", "10.10.0.4/24", "10.10.0.5/24"}
	for i, d := range p.Devices {
		if d.Address != want[i] || d.Interface != "vlan10" || d.Bridge != "br0" || len(d.Changes) != 3 {
			t.Errorf("%s: %+v, want %s", d.Label, d, want[i])
		}
	}
	if dev(n, "access1").Config("vlan10") != nil {
		t.Fatal("planning wrote config")
	}

	req["save"] = true
	var res struct {
		Results []struct {
			Label, Status, Error string
			Saved                bool
		}
	}
	post(t, s, "/api/network/apply", req, &res, 200)
	for _, r := range res.Results {
		if r.Status != "applied" || !r.Saved {
			t.Errorf("%s: %+v", r.Label, r)
		}
	}
	id, lower, addrs := vlanIf(dev(n, "dist1"), "vlan10")
	if id != 10.0 || lower != "br0" || strings.Join(addrs, " ") != "10.10.0.3" {
		t.Errorf("dist1 vlan10: id %v on %v with %v", id, lower, addrs)
	}
	// The bridge itself has to be in the VLAN, tagged, or nothing
	// reaches the VLAN interface.
	tagged, _ := vlanOf(dev(n, "dist1"), 10)
	found := false
	for _, m := range tagged {
		found = found || m == "br0"
	}
	if !found {
		t.Errorf("dist1 br0 is not a tagged member of VLAN 10: %v", tagged)
	}

	// Again: everybody keeps the address it has.
	p = netPlan{}
	post(t, s, "/api/network/plan", req, &p, 200)
	for i, d := range p.Devices {
		if len(d.Changes) != 0 || d.Address != want[i] {
			t.Errorf("second plan, %s: %+v", d.Label, d)
		}
	}
	post(t, s, "/api/network/apply", req, &res, 200)
	for _, r := range res.Results {
		if r.Status != "unchanged" {
			t.Errorf("second apply, %s: %+v", r.Label, r)
		}
	}

	// The network shows up in the overview with its four members and
	// the one that was there before.
	var topo struct {
		Nets []struct {
			Prefix  string
			Members []struct{ Node, Port, Address string }
		}
	}
	post(t, s, "/api/refresh", nil, &topo, 200)
	members := 0
	for _, net := range topo.Nets {
		if net.Prefix == "10.10.0.0/24" {
			members = len(net.Members)
		}
	}
	if members != 5 {
		t.Errorf("10.10.0.0/24 has %d members in the overview, want 5", members)
	}

	// A switch without the VLAN stops the whole thing, before anything
	// is written anywhere.
	req["nodes"] = []string{ids["access1"], ids["core2"]}
	p = netPlan{}
	post(t, s, "/api/network/plan", req, &p, 200)
	if p.OK || !strings.Contains(p.Devices[1].Error, "VLAN 10 is not set up") {
		t.Errorf("switch without the VLAN: %+v", p.Devices[1])
	}
	post(t, s, "/api/network/apply", req, nil, http.StatusConflict)

	for _, tc := range []struct {
		name string
		req  map[string]any
		want string
	}{
		{"prefix", map[string]any{"vid": 10, "prefix": "10.10.0.0", "nodes": []string{ids["access1"]}}, "prefix length"},
		{"vid", map[string]any{"vid": 0, "prefix": "10.10.0.0/24", "nodes": []string{ids["access1"]}}, "1 to 4094"},
		{"nodes", map[string]any{"vid": 10, "prefix": "10.10.0.0/24", "nodes": []string{}}, "no switches"},
	} {
		if body := post(t, s, "/api/network/plan", tc.req, nil, 400); !strings.Contains(body, tc.want) {
			t.Errorf("%s: got %s, want %q", tc.name, body, tc.want)
		}
	}
}

// A network with room for two cannot take three.
func TestNetworkRunsOut(t *testing.T) {
	s, _, ids := lab(t)
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e3", "access2", "e3", 20), nil, 200)
	var p netPlan
	post(t, s, "/api/network/plan", map[string]any{
		"vid": 20, "prefix": "10.20.0.0/30",
		"nodes": []string{ids["access1"], ids["dist1"], ids["dist2"]},
	}, &p, 200)
	if p.OK || p.Devices[0].Address != "10.20.0.1/30" || p.Devices[1].Address != "10.20.0.2/30" ||
		!strings.Contains(p.Devices[2].Error, "no free addresses left") {
		t.Fatalf("plan: %+v", p.Devices)
	}
}
