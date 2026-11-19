package server_test

import (
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

type addrPlan struct {
	Label     string
	Changes   []string
	Warnings  []string
	Error     string
	Dangerous bool
}

// lab is a server on the lab network, which has addresses in it:
// 10.0.0.N/24 on vlan1 of every switch and a routed link between the
// cores.
func lab(t *testing.T) (*server.Server, *sim.Network, map[string]string) {
	t.Helper()
	n := sim.Lab()
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	ids := map[string]string{}
	for _, d := range n.Devices {
		pd, err := proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: sim.Pass})
		if err != nil {
			t.Fatal(err)
		}
		ids[d.Name] = pd.ID
	}
	s := server.New(proj, fstest.MapFS{})
	s.ProbeAll(t.Context())
	return s, n, ids
}

func addrReq(node, port, address string, remove bool) map[string]any {
	return map[string]any{"node": node, "port": port, "address": address, "remove": remove}
}

// ips is the IPv4 addresses in the config of an interface.
func ips(d *sim.Device, port string) []string {
	fam, _ := d.Config(port)["ietf-ip:ipv4"].(map[string]any)
	list, _ := fam["address"].([]any)
	var out []string
	for _, a := range list {
		out = append(out, a.(map[string]any)["ip"].(string))
	}
	return out
}

func TestAddAndRemoveAddress(t *testing.T) {
	s, n, ids := lab(t)
	access1 := dev(n, "access1")

	// A preview changes nothing.
	var p addrPlan
	req := addrReq(ids["access1"], "e7", "172.16.5.1/24", false)
	post(t, s, "/api/address/plan", req, &p, 200)
	if p.Error != "" || len(p.Changes) != 1 || p.Label != "access1" || len(ips(access1, "e7")) != 0 {
		t.Fatalf("plan %+v, config %v", p, ips(access1, "e7"))
	}

	req["save"] = true
	var res struct{ Applied, Saved bool }
	post(t, s, "/api/address/apply", req, &res, 200)
	if !res.Applied || !res.Saved || strings.Join(ips(access1, "e7"), " ") != "172.16.5.1" {
		t.Fatalf("apply %+v, config %v", res, ips(access1, "e7"))
	}
	// Asking for it again has nothing to do.
	p = addrPlan{}
	post(t, s, "/api/address/plan", req, &p, 200)
	if p.Error != "" || len(p.Changes) != 0 {
		t.Fatalf("second plan %+v", p)
	}

	// A second address on the same interface goes next to the first.
	post(t, s, "/api/address/apply", addrReq(ids["access1"], "e7", "172.16.5.2/24", false), &res, 200)
	if strings.Join(ips(access1, "e7"), " ") != "172.16.5.1 172.16.5.2" {
		t.Fatalf("after second add: %v", ips(access1, "e7"))
	}

	// e7 has no link, so the device does not use the address yet. It
	// is taken all the same, also over IPv6 where the key has colons.
	p = addrPlan{}
	post(t, s, "/api/address/plan", addrReq(ids["core2"], "e7", "172.16.5.2/24", false), &p, 200)
	if !strings.Contains(p.Error, "already used by access1 on e7") {
		t.Fatalf("an address on a port without link was handed out twice: %+v", p)
	}
	post(t, s, "/api/address/apply", addrReq(ids["access1"], "e7", "2001:db8:5::1/64", false), &res, 200)
	post(t, s, "/api/address/apply", addrReq(ids["access1"], "e7", "2001:db8:5::1/64", true), &res, 200)
	if fam, _ := access1.Config("e7")["ietf-ip:ipv6"].(map[string]any); fam == nil || len(fam["address"].([]any)) != 0 {
		t.Fatalf("IPv6 address not removed: %v", access1.Config("e7"))
	}

	post(t, s, "/api/address/apply", addrReq(ids["access1"], "e7", "172.16.5.1/24", true), &res, 200)
	if !res.Applied || strings.Join(ips(access1, "e7"), " ") != "172.16.5.2" {
		t.Fatalf("after remove: %+v %v", res, ips(access1, "e7"))
	}
}

func TestAddressRefusals(t *testing.T) {
	s, n, ids := lab(t)

	for _, tc := range []struct {
		name, node, port, addr string
		remove                 bool
		want                   string
	}{
		{"taken by another device", "access1", "e7", "10.0.0.2/24", false, "already used by core2"},
		{"taken on another interface", "core1", "e6", "10.0.0.1/24", false, "already used by core1"},
		{"same network twice on a device", "access1", "e7", "10.0.0.99/24", false, "cannot be in the same network"},
		{"not in config", "access1", "e7", "172.16.9.9/24", true, "is not set in the configuration"},
		{"same address, another prefix length", "access1", "vlan1", "10.0.0.5/16", false, "Remove it first"},
	} {
		var p addrPlan
		post(t, s, "/api/address/plan", addrReq(ids[tc.node], tc.port, tc.addr, tc.remove), &p, 200)
		if !strings.Contains(p.Error, tc.want) {
			t.Errorf("%s: error %q, want %q", tc.name, p.Error, tc.want)
		}
		post(t, s, "/api/address/apply", addrReq(ids[tc.node], tc.port, tc.addr, tc.remove), nil, http.StatusConflict)
	}
	for _, tc := range []struct{ name, addr, want string }{
		{"no prefix", "10.9.9.9", "prefix length"},
		{"network address", "10.9.9.0/24", "network address"},
		{"broadcast address", "10.9.9.255/24", "broadcast address"},
		{"multicast", "224.0.0.5/24", "cannot be the address"},
	} {
		if body := post(t, s, "/api/address/plan", addrReq(ids["access1"], "e7", tc.addr, false), nil, 400); !strings.Contains(body, tc.want) {
			t.Errorf("%s: got %s, want %q", tc.name, body, tc.want)
		}
	}
	// A /31 has no network or broadcast address to avoid.
	p := addrPlan{}
	post(t, s, "/api/address/plan", addrReq(ids["access1"], "e7", "172.16.7.0/31", false), &p, 200)
	if p.Error != "" || len(p.Changes) != 1 {
		t.Errorf("/31: %+v", p)
	}

	// A port in a bridge cannot have an address.
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e3", "access1", "e4", 10), nil, 200)
	p = addrPlan{}
	post(t, s, "/api/address/plan", addrReq(ids["access1"], "e3", "172.16.8.1/24", false), &p, 200)
	if !strings.Contains(p.Error, "bridge port cannot have an address") {
		t.Errorf("bridge port: %+v", p)
	}

	// Another prefix length than the rest of the network is allowed
	// but pointed out.
	p = addrPlan{}
	post(t, s, "/api/address/plan", addrReq(ids["access1"], "vlan1", "10.0.0.77/25", false), &p, 200)
	if p.Error != "" || len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "another prefix length") {
		t.Errorf("prefix length: %+v", p)
	}
	_ = n
}

// Removing the address the tool reaches the device on needs an explicit
// yes.
func TestRemoveManagementAddress(t *testing.T) {
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	d := n.Devices[0]
	// The fake devices all answer on 127.0.0.1, so that is the
	// management address here.
	d.Addr("e8", "127.0.0.1/8")

	proj, _ := project.Open("")
	pd, _ := proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: sim.Pass})
	s := server.New(proj, fstest.MapFS{})
	s.ProbeAll(t.Context())

	req := addrReq(pd.ID, "e8", "127.0.0.1/8", true)
	var p addrPlan
	post(t, s, "/api/address/plan", req, &p, 200)
	if !p.Dangerous || len(p.Warnings) != 1 || p.Error != "" {
		t.Fatalf("plan %+v", p)
	}
	post(t, s, "/api/address/apply", req, nil, http.StatusConflict)
	if len(ips(d, "e8")) != 1 {
		t.Fatal("removed without confirmation")
	}
	req["confirm"] = true
	post(t, s, "/api/address/apply", req, nil, 200)
	if len(ips(d, "e8")) != 0 {
		t.Fatal("not removed after confirmation")
	}
}
