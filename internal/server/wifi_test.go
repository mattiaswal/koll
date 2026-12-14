package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/wifi"
)

type wifiPlan struct {
	OK, Dangerous bool
	Warnings      []string
	Devices       []struct {
		Label, Bridge, Error string
		AP                   bool
		VID                  int
		Interfaces           []struct {
			Name, Radio, Band string
			New               bool
		}
		Changes, Warnings []string
	}
}

func (p wifiPlan) device(t *testing.T, label string) (d struct {
	Label, Bridge, Error string
	AP                   bool
	VID                  int
	Interfaces           []struct {
		Name, Radio, Band string
		New               bool
	}
	Changes, Warnings []string
}) {
	t.Helper()
	for _, d := range p.Devices {
		if d.Label == label {
			return d
		}
	}
	t.Fatalf("no %s in the plan: %+v", label, p)
	return
}

// radios is the demo network where the two access switches have a
// radio for 2.4 GHz and one for 5 GHz.
func radios(t *testing.T) (*server.Server, *sim.Network, map[string]string) {
	n := sim.Demo()
	for _, name := range []string{"access1", "access2"} {
		dev(n, name).Radio("radio0", "2.4GHz", "2.4GHz")
		dev(n, name).Radio("radio1", "5GHz", "5GHz", "6GHz")
	}
	return serve(t, n)
}

// ap is what a fake device has configured on a wifi interface.
func ap(d *sim.Device, name string) (radio any, ap, port map[string]any) {
	c := d.Config(name)
	w, _ := c["infix-interfaces:wifi"].(map[string]any)
	ap, _ = w["access-point"].(map[string]any)
	port, _ = c["infix-interfaces:bridge-port"].(map[string]any)
	return w["radio"], ap, port
}

func has(list []string, part string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(s, part) })
}

// An SSID on two access points, both bands, in a VLAN that is taken to
// a port on core1. The switches in between were never pointed at.
func TestSSIDWithVLANAndUplink(t *testing.T) {
	s, n, ids := radios(t)
	req := map[string]any{
		"ssid": "Guest Net", "nodes": []string{ids["access1"], ids["access2"]},
		"bands": []string{"2.4GHz", "5GHz"}, "passphrase": "correct horse",
		"roaming": true, "steering": true, "vid": 30,
		"uplink": map[string]string{"node": ids["core1"], "port": "e5"},
	}
	var p wifiPlan
	post(t, s, "/api/wifi/plan", req, &p, 200)
	// The VLAN takes the shortest way, so nothing is a loop and no
	// spanning tree is turned on, though the switches are in a ring.
	if !p.OK || len(p.Devices) != 6 {
		t.Fatalf("plan: %+v", p)
	}
	for _, d := range p.Devices {
		if has(d.Changes, "spanning tree") {
			t.Errorf("%s: spanning tree with no loop: %v", d.Label, d.Changes)
		}
	}
	// With the redundant links it goes around the ring too, and that
	// takes spanning tree.
	req["redundant"] = true
	post(t, s, "/api/wifi/plan", req, &p, 200)
	if d := p.device(t, "access1"); !p.OK || len(p.Devices) != 6 || !has(d.Changes, "spanning tree") {
		t.Fatalf("redundant plan: %+v", p)
	}
	delete(req, "redundant")
	p = wifiPlan{}
	post(t, s, "/api/wifi/plan", req, &p, 200)
	a1 := p.device(t, "access1")
	if !a1.AP || len(a1.Interfaces) != 2 || a1.Interfaces[0].Name != "wifi0" || a1.Interfaces[0].Radio != "radio0" ||
		a1.Interfaces[1].Name != "wifi1" || a1.Interfaces[1].Band != "5GHz" || a1.Bridge != "br0" {
		t.Errorf("access1: %+v", a1)
	}
	if d := p.device(t, "dist1"); d.AP || len(d.Changes) == 0 {
		t.Errorf("dist1 only carries the VLAN: %+v", d)
	}
	if stp(dev(n, "access1")) {
		t.Error("planning turned spanning tree on")
	}
	// With roaming, the access points need an address in the VLAN.
	if !has(a1.Warnings, "IP network on a VLAN") {
		t.Errorf("no word about the address roaming needs: %v", a1.Warnings)
	}
	if dev(n, "access1").Config("wifi0") != nil || len(dev(n, "access1").Keys()) != 0 {
		t.Fatal("planning wrote config")
	}

	var res struct {
		Results []struct{ Label, Status, Error string }
	}
	post(t, s, "/api/wifi/apply", req, &res, 200)
	for _, r := range res.Results {
		if r.Status != "applied" {
			t.Errorf("%s: %+v", r.Label, r)
		}
	}
	for _, name := range []string{"access1", "access2"} {
		d := dev(n, name)
		if keys := d.Keys(); len(keys) != 1 || keys[0] != "wifi-Guest-Net" {
			t.Errorf("%s keystore: %v", name, keys)
		}
		radio, low, port := ap(d, "wifi0")
		sec, _ := low["security"].(map[string]any)
		roam, _ := low["roaming"].(map[string]any)
		r, _ := roam["dot11r"].(map[string]any)
		v, _ := roam["dot11v"].(map[string]any)
		if radio != "radio0" || low["ssid"] != "Guest Net" || sec["secret"] != "wifi-Guest-Net" || sec["mode"] != "auto" ||
			r["mobility-domain"] != "hash" || roam["dot11k"] == nil || v["band-steering"] != true {
			t.Errorf("%s wifi0: radio %v, %v", name, radio, low)
		}
		if port["bridge"] != "br0" || port["pvid"] != 30.0 {
			t.Errorf("%s wifi0 port: %v", name, port)
		}
		if radio, _, _ := ap(d, "wifi1"); radio != "radio1" {
			t.Errorf("%s wifi1 is on %v", name, radio)
		}
		tagged, untagged := vlanOf(d, 30)
		if len(tagged) != 1 || tagged[0] != "e1" || len(untagged) != 2 || untagged[0] != "wifi0" || untagged[1] != "wifi1" {
			t.Errorf("%s VLAN 30: tagged %v, untagged %v", name, tagged, untagged)
		}
	}
	if _, untagged := vlanOf(dev(n, "core1"), 30); len(untagged) != 1 || untagged[0] != "e5" {
		t.Errorf("core1 uplink: %v", untagged)
	}

	// The uplink can carry the VLAN tagged instead, as a port that
	// has other VLANs too. Here it is an access port already, and one
	// port cannot be both, which is said.
	req["uplinkTagged"] = true
	post(t, s, "/api/wifi/plan", req, &p, 200)
	if d := p.device(t, "core1"); p.OK || !strings.Contains(d.Error, "e5 is untagged in VLAN 30 already") {
		t.Errorf("tagged uplink on an access port: %+v", d)
	}
	delete(req, "uplinkTagged")
	p = wifiPlan{}

	// Asked again, and without the passphrase, there is nothing to do.
	delete(req, "passphrase")
	post(t, s, "/api/wifi/plan", req, &p, 200)
	for _, d := range p.Devices {
		if d.Error != "" || len(d.Changes) != 0 {
			t.Errorf("%s the second time: %+v", d.Label, d)
		}
	}
	// The map knows the new access points.
	var topo struct {
		Nodes []struct {
			Label string
			Info  struct {
				Radios     []struct{ Name, Band string }
				Interfaces []struct {
					Name string
					Wifi struct{ SSID string }
				}
			}
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
	json.Unmarshal(rec.Body.Bytes(), &topo)
	found := false
	for _, node := range topo.Nodes {
		for _, i := range node.Info.Interfaces {
			found = found || (node.Label == "access1" && len(node.Info.Radios) == 2 && i.Name == "wifi1" && i.Wifi.SSID == "Guest Net")
		}
	}
	if !found {
		t.Errorf("access1 is not read with its radios and wifi1")
	}
}

// A second band for an SSID that is there: the passphrase is the one in
// use, and steering is turned on on the 2.4 GHz interface, which the
// user did not pick.
func TestSSIDGetsAHigherBand(t *testing.T) {
	s, n, ids := radios(t)
	d := dev(n, "access1")
	d.SetConfig("br0", map[string]any{"type": "infix-if-type:bridge"})
	req := map[string]any{
		"ssid": "office", "nodes": []string{ids["access1"]}, "bands": []string{"2.4GHz"},
		"passphrase": "longenough", "security": "wpa2-personal", "names": map[string]string{"2.4GHz": "wifi5"},
	}
	post(t, s, "/api/wifi/apply", req, nil, 200)
	_, low, port := ap(d, "wifi5")
	if low["ssid"] != "office" || low["roaming"] != nil || port["bridge"] != "br0" || port["pvid"] != nil {
		t.Fatalf("wifi5: %v, port %v", low, port)
	}

	req = map[string]any{"ssid": "office", "nodes": []string{ids["access1"]}, "bands": []string{"5GHz"}, "names": map[string]string{"5GHz": "wifi5"}, "steering": true}
	var p wifiPlan
	post(t, s, "/api/wifi/plan", req, &p, 200)
	a := p.device(t, "access1")
	if !p.OK || len(a.Interfaces) != 2 || a.Interfaces[0].Name != "wifi5" || a.Interfaces[0].New || a.Interfaces[1].Name != "wifi0" || !a.Interfaces[1].New {
		t.Fatalf("plan: %+v", p)
	}
	if !has(a.Changes, "wifi5: steer clients that can to 5GHz") || !has(a.Warnings, "so wifi0 is used for 5GHz") {
		t.Errorf("changes %v, warnings %v", a.Changes, a.Warnings)
	}
	post(t, s, "/api/wifi/apply", req, nil, 200)
	_, low, _ = ap(d, "wifi5")
	roam, _ := low["roaming"].(map[string]any)
	if v, _ := roam["dot11v"].(map[string]any); v["band-steering"] != true || roam["dot11r"] != nil {
		t.Errorf("wifi5 roaming: %v", roam)
	}
	_, high, port := ap(d, "wifi0")
	sec, _ := high["security"].(map[string]any)
	if sec["secret"] != "wifi-office" || sec["mode"] != "wpa2-personal" || port["bridge"] != "br0" {
		t.Errorf("wifi0: %v, port %v", high, port)
	}
}

func TestSSIDRefusals(t *testing.T) {
	n := sim.Demo()
	a1, a2, d1 := dev(n, "access1"), dev(n, "access2"), dev(n, "dist1")
	a1.Radio("radio0", "", "2.4GHz", "5GHz")
	a2.Radio("radio0", "5GHz", "5GHz")
	d1.Radio("radio0", "5GHz", "5GHz")
	d1.Country = "00"
	c2 := dev(n, "core2")
	c2.Radio("radio0", "", "2.4GHz", "5GHz")
	c2.SetConfig("wifi0", map[string]any{"type": "infix-if-type:wifi", "infix-interfaces:wifi": map[string]any{
		"radio": "radio0", "station": map[string]any{"ssid": "elsewhere"}}})
	s, _, ids := serve(t, n)
	base := func(node string) map[string]any {
		return map[string]any{"ssid": "x", "nodes": []string{ids[node]}, "bands": []string{"5GHz"}, "passphrase": "longenough"}
	}
	plan := func(req map[string]any) wifiPlan {
		t.Helper()
		var p wifiPlan
		post(t, s, "/api/wifi/plan", req, &p, 200)
		return p
	}

	// No bridge and no VLAN: there is nowhere for the clients to go.
	if p := plan(base("access2")); p.OK || !strings.Contains(p.Devices[0].Error, "no bridge") {
		t.Errorf("no bridge: %+v", p)
	}
	post(t, s, "/api/wifi/apply", base("access2"), nil, 409)
	if p := plan(base("dist1")); p.OK || !strings.Contains(p.Devices[0].Error, "country code") {
		t.Errorf("no country code: %+v", p)
	}
	if p := plan(base("core1")); p.OK || !strings.Contains(p.Devices[0].Error, "no wifi radio") {
		t.Errorf("no radio: %+v", p)
	}
	req := base("access2")
	req["bands"] = []string{"2.4GHz"}
	if p := plan(req); p.OK || !strings.Contains(p.Devices[0].Error, "no radio for 2.4GHz") {
		t.Errorf("wrong band: %+v", p)
	}
	req = base("access2")
	delete(req, "passphrase")
	req["vid"] = 7
	if p := plan(req); p.OK || !strings.Contains(p.Devices[0].Error, "passphrase is needed") {
		t.Errorf("no passphrase: %+v", p)
	}
	for _, bad := range []map[string]any{
		{"ssid": ""}, {"passphrase": "short"}, {"bands": []string{"7GHz"}}, {"vid": 5000}, {"names": map[string]string{"5GHz": "has space"}},
		{"bands": []string{"2.4GHz", "5GHz"}, "names": map[string]string{"2.4GHz": "wifi3", "5GHz": "wifi3"}},
		{"uplink": map[string]string{"node": ids["core1"], "port": "e5"}},
	} {
		req := base("access2")
		for k, v := range bad {
			req[k] = v
		}
		post(t, s, "/api/wifi/plan", req, nil, 400)
	}

	// A radio with a station on it cannot have an access point.
	a2.SetConfig("wifi3", map[string]any{"type": "infix-if-type:wifi", "infix-interfaces:wifi": map[string]any{
		"radio": "radio0", "station": map[string]any{"ssid": "elsewhere"}}})
	req = base("access2")
	req["vid"] = 7
	if p := plan(req); p.OK || !strings.Contains(p.Devices[0].Error, "wifi3 is a station on radio0") {
		t.Errorf("station on the radio: %+v", p)
	}

	// The same for a radio that has no band set, as that of a station
	// has not: it follows its access point.
	req = base("core2")
	req["vid"] = 7
	if p := plan(req); p.OK || !strings.Contains(p.Devices[0].Error, "wifi0 is a station on radio0") {
		t.Errorf("station on a radio without a band: %+v", p)
	}

	// A radio that is not in use is set to the band that is asked for.
	// The VLAN stays on the access point, and that is said.
	req = base("access1")
	req["vid"] = 7
	p := plan(req)
	if !p.OK || !has(p.Devices[0].Changes, "set radio0 to 5GHz") || !has(p.Devices[0].Warnings, "VLAN 7 has no other port here") {
		t.Fatalf("unset radio: %+v", p)
	}
	post(t, s, "/api/wifi/apply", req, nil, 200)
	if a1.RadioBand("radio0") != "5GHz" {
		t.Errorf("radio0 is on %q", a1.RadioBand("radio0"))
	}
	if _, untagged := vlanOf(a1, 7); len(untagged) != 1 || untagged[0] != "wifi0" {
		t.Errorf("VLAN 7 on access1: %v", untagged)
	}
}

// One SSID can be in different VLANs on different access points. With
// roaming that is said, since a client that moves keeps its address.
func TestSSIDVLANPerAccessPoint(t *testing.T) {
	s, n, ids := radios(t)
	req := map[string]any{
		"ssid": "site", "nodes": []string{ids["access1"], ids["access2"]}, "bands": []string{"5GHz"},
		"passphrase": "longenough", "roaming": true, "vid": 10, "vids": map[string]int{ids["access2"]: 20},
	}
	var p wifiPlan
	post(t, s, "/api/wifi/plan", req, &p, 200)
	if !p.OK || !has(p.Warnings, "different VLANs") {
		t.Fatalf("plan: %+v", p)
	}
	post(t, s, "/api/wifi/apply", req, nil, 200)
	if _, u := vlanOf(dev(n, "access1"), 10); len(u) != 1 {
		t.Errorf("access1 VLAN 10: %v", u)
	}
	if _, u := vlanOf(dev(n, "access2"), 20); len(u) != 1 || u[0] != "wifi0" {
		t.Errorf("access2 VLAN 20: %v", u)
	}
}

// A device that takes the config and does not start the access point
// is a failure, and the next device is left alone.
func TestSSIDNotPutIntoEffect(t *testing.T) {
	defer func(d time.Duration) { wifi.VerifyWait = d }(wifi.VerifyWait)
	wifi.VerifyWait = 200 * time.Millisecond
	s, n, ids := radios(t)
	dev(n, "access1").StuckDataplane = true
	req := map[string]any{
		"ssid": "x", "nodes": []string{ids["access1"], ids["access2"]}, "bands": []string{"5GHz"},
		"passphrase": "longenough", "vid": 10,
	}
	var res struct {
		Results []struct{ Label, Status, Error string }
	}
	post(t, s, "/api/wifi/apply", req, &res, 200)
	if len(res.Results) != 2 || res.Results[0].Status != "failed" || !strings.Contains(res.Results[0].Error, "did not put it into effect") || res.Results[1].Status != "skipped" {
		t.Fatalf("results: %+v", res.Results)
	}
	if dev(n, "access2").Config("wifi0") != nil {
		t.Error("access2 was written after access1 failed")
	}
}

// Each band is an interface of its own, and can be given its own name.
// A name that is asked for on one band is not handed to another.
func TestSSIDNamePerBand(t *testing.T) {
	s, n, ids := radios(t)
	req := map[string]any{
		"ssid": "x", "nodes": []string{ids["access1"]}, "bands": []string{"2.4GHz", "5GHz"},
		"passphrase": "longenough", "vid": 10, "names": map[string]string{"5GHz": "wifi0"},
	}
	var p wifiPlan
	post(t, s, "/api/wifi/plan", req, &p, 200)
	a := p.device(t, "access1")
	if !p.OK || len(a.Interfaces) != 2 || a.Interfaces[0].Name != "wifi1" || a.Interfaces[0].Band != "2.4GHz" || a.Interfaces[1].Name != "wifi0" {
		t.Fatalf("plan: %+v", p)
	}
	req["names"] = map[string]string{"2.4GHz": "guest24", "5GHz": "guest5"}
	req["uplink"] = map[string]string{"node": ids["core1"], "port": "e5"}
	req["uplinkTagged"] = true
	post(t, s, "/api/wifi/apply", req, nil, 200)
	if radio, _, _ := ap(dev(n, "access1"), "guest24"); radio != "radio0" {
		t.Errorf("guest24 is on %v", radio)
	}
	// The uplink carries the VLAN tagged when that is asked for.
	if tagged, untagged := vlanOf(dev(n, "core1"), 10); len(untagged) != 0 || !slices.Contains(tagged, any("e5")) {
		t.Errorf("core1 uplink: tagged %v, untagged %v", tagged, untagged)
	}
	if radio, _, _ := ap(dev(n, "access1"), "guest5"); radio != "radio1" {
		t.Errorf("guest5 is on %v", radio)
	}
}
