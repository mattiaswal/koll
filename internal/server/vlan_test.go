package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/vlan"
)

// demo returns a server with all six demo switches added, and the node
// ID of each switch by name.
func demo(t *testing.T) (*server.Server, *sim.Network, map[string]string) {
	t.Helper()
	n := sim.Demo()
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

func post(t *testing.T, h http.Handler, path string, body, out any, want int) string {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", path, bytes.NewReader(raw)))
	if rec.Code != want {
		t.Fatalf("POST %s: status %d, want %d: %s", path, rec.Code, want, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Body.String()
}

func dev(n *sim.Network, name string) *sim.Device {
	for _, d := range n.Devices {
		if d.Name == name {
			return d
		}
	}
	return nil
}

func request(ids map[string]string, a, ap, b, bp string, vid int) map[string]any {
	return map[string]any{
		"a":   map[string]string{"node": ids[a], "port": ap},
		"b":   map[string]string{"node": ids[b], "port": bp},
		"vid": vid,
	}
}

// vlanOf returns the tagged and untagged ports of a VLAN on br0.
func vlanOf(d *sim.Device, vid float64) (tagged, untagged []any) {
	br, _ := d.Config("br0")["infix-interfaces:bridge"].(map[string]any)
	vlans, _ := br["vlans"].(map[string]any)
	list, _ := vlans["vlan"].([]any)
	for _, v := range list {
		v := v.(map[string]any)
		if v["vid"] == vid {
			tagged, _ = v["tagged"].([]any)
			untagged, _ = v["untagged"].([]any)
		}
	}
	return
}

// A VLAN from access1 to access2 has to cross dist1 and dist2, which
// the user never pointed at.
func TestVLANAcrossSwitches(t *testing.T) {
	s, n, ids := demo(t)
	req := request(ids, "access1", "e5", "access2", "e6", 10)

	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	var path []string
	for _, d := range plan.Devices {
		path = append(path, d.Label)
	}
	if !plan.OK || !reflect.DeepEqual(path, []string{"access1", "dist1", "dist2", "access2"}) {
		t.Fatalf("plan ok=%v path=%v", plan.OK, path)
	}
	if dev(n, "dist1").Config("br0") != nil {
		t.Fatal("planning wrote config")
	}

	req["save"] = true
	var res struct {
		Results []vlan.Outcome `json:"results"`
	}
	post(t, s, "/api/vlan/apply", req, &res, 200)
	for _, o := range res.Results {
		if o.Status != "applied" || !o.Saved {
			t.Fatalf("outcome %+v", o)
		}
	}

	want := map[string]struct{ tagged, untagged []any }{
		"access1": {[]any{"e1"}, []any{"e5"}},
		"dist1":   {[]any{"e3", "e2"}, nil},
		"dist2":   {[]any{"e2", "e3"}, nil},
		"access2": {[]any{"e1"}, []any{"e6"}},
	}
	for name, w := range want {
		d := dev(n, name)
		tagged, untagged := vlanOf(d, 10)
		if !reflect.DeepEqual(tagged, w.tagged) || !reflect.DeepEqual(untagged, w.untagged) {
			t.Errorf("%s: tagged %v untagged %v, want %v %v", name, tagged, untagged, w.tagged, w.untagged)
		}
		if !d.Saved() {
			t.Errorf("%s: not saved to startup", name)
		}
	}
	port, _ := dev(n, "access1").Config("e5")["infix-interfaces:bridge-port"].(map[string]any)
	if port["bridge"] != "br0" || port["pvid"] != 10.0 {
		t.Errorf("access1 e5 bridge-port: %v", port)
	}
	if dev(n, "core1").Config("br0") != nil {
		t.Error("core1 is off the path and was touched")
	}

	// Read back from operational state, the three links on the path
	// carry the VLAN tagged at both ends and no other link has it.
	var topo struct {
		Links []struct {
			A, B  struct{ Node, Port string }
			VLANs []struct {
				VID  int
				A, B string
			}
			Mismatch bool
		}
	}
	post(t, s, "/api/refresh", nil, &topo, 200)
	carrying := 0
	for _, l := range topo.Links {
		if l.Mismatch {
			t.Errorf("link %+v has a VLAN mismatch", l)
		}
		for _, v := range l.VLANs {
			if v.VID != 10 || v.A != "tagged" || v.B != "tagged" {
				t.Errorf("link %+v: unexpected VLAN %+v", l, v)
			}
			carrying++
		}
	}
	if carrying != 3 {
		t.Errorf("%d links carry VLAN 10, want 3", carrying)
	}

	// The same request again has nothing left to do.
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	for _, d := range plan.Devices {
		if len(d.Changes) != 0 {
			t.Errorf("%s: second plan still has changes %v", d.Label, d.Changes)
		}
	}
	post(t, s, "/api/vlan/apply", req, &res, 200)
	for _, o := range res.Results {
		if o.Status != "unchanged" {
			t.Errorf("second apply: %+v", o)
		}
	}

	// A second VLAN reuses the bridge. The old access port is refused.
	post(t, s, "/api/vlan/plan", request(ids, "access1", "e7", "access2", "e7", 20), &plan, 200)
	if !plan.OK || plan.Devices[0].Bridge != "br0" {
		t.Fatalf("second VLAN: %+v", plan.Devices[0])
	}
	post(t, s, "/api/vlan/plan", request(ids, "access1", "e5", "access2", "e7", 20), &plan, 200)
	if plan.OK || !strings.Contains(plan.Devices[0].Error, "VLAN 10") {
		t.Fatalf("reused access port was accepted: %+v", plan.Devices[0])
	}
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e5", "access2", "e7", 20), nil, 409)
}

// remote1 is only reachable by wifi, and a VLAN is not sent that way.
func TestVLANNotOverWifi(t *testing.T) {
	n := sim.DemoWifi()
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	s := server.New(proj, fstest.MapFS{})
	var g struct {
		Nodes []struct {
			ID, Label string
			Managed   bool
		}
	}
	post(t, s, "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": sim.Pass,
	}, &g, 200)
	ids := map[string]string{}
	for _, node := range g.Nodes {
		if node.Managed {
			ids[node.Label] = node.ID
		}
	}
	if len(ids) != 7 {
		t.Fatalf("spread found %d devices, want 7 with the one behind wifi", len(ids))
	}
	body := post(t, s, "/api/vlan/plan", request(ids, "remote1", "e1", "access2", "e5", 10), nil, 400)
	if !strings.Contains(body, "no path") {
		t.Fatalf("got %s, want no path", body)
	}
}

// In the lab network the two far access switches are seven switches
// apart, and the five between them all get the VLAN.
func TestVLANLongPath(t *testing.T) {
	n := sim.Lab()
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	s := server.New(proj, fstest.MapFS{})
	var g struct {
		Nodes []struct {
			ID, Label string
			Managed   bool
		}
	}
	post(t, s, "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": sim.Pass,
	}, &g, 200)
	ids := map[string]string{}
	for _, node := range g.Nodes {
		if node.Managed {
			ids[node.Label] = node.ID
		}
	}
	if len(ids) != 10 || len(g.Nodes) != 16 {
		t.Fatalf("got %d devices and %d nodes, want 10 and 16 with the hosts", len(ids), len(g.Nodes))
	}

	var res struct {
		Results []vlan.Outcome `json:"results"`
	}
	post(t, s, "/api/vlan/apply", request(ids, "access5", "e5", "access4", "e5", 40), &res, 200)
	var path []string
	for _, o := range res.Results {
		if o.Status != "applied" {
			t.Fatalf("outcome %+v", o)
		}
		path = append(path, o.Label)
	}
	want := []string{"access5", "access3", "access1", "dist1", "dist2", "access2", "access4"}
	if !reflect.DeepEqual(path, want) {
		t.Fatalf("path %v, want %v", path, want)
	}
	for _, name := range want[1:6] {
		tagged, untagged := vlanOf(dev(n, name), 40)
		if len(tagged) != 2 || untagged != nil {
			t.Errorf("%s: tagged %v untagged %v, want two tagged ports", name, tagged, untagged)
		}
	}
}

// Picking the uplink at both ends gives a VLAN that is tagged all the
// way, with no access port anywhere.
func TestVLANBetweenUplinks(t *testing.T) {
	s, n, ids := demo(t)
	var res struct {
		Plan    vlan.Plan      `json:"plan"`
		Results []vlan.Outcome `json:"results"`
	}
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e1", "access2", "e1", 50), &res, 200)
	if len(res.Results) != 4 || len(res.Plan.Devices[0].Warnings) != 1 {
		t.Fatalf("results %+v, first device %+v", res.Results, res.Plan.Devices[0])
	}
	for name, ports := range map[string]int{"access1": 1, "dist1": 2, "dist2": 2, "access2": 1} {
		tagged, untagged := vlanOf(dev(n, name), 50)
		if len(tagged) != ports || untagged != nil {
			t.Errorf("%s: tagged %v untagged %v, want %d tagged and none untagged", name, tagged, untagged, ports)
		}
	}
	if port, _ := dev(n, "access1").Config("e1")["infix-interfaces:bridge-port"].(map[string]any); port["pvid"] != nil {
		t.Errorf("access1 e1 got a pvid: %v", port)
	}
}

func TestVLANSameSwitch(t *testing.T) {
	s, n, ids := demo(t)
	post(t, s, "/api/vlan/apply", request(ids, "core1", "e5", "core1", "e6", 30), nil, 200)
	tagged, untagged := vlanOf(dev(n, "core1"), 30)
	if tagged != nil || !reflect.DeepEqual(untagged, []any{"e5", "e6"}) {
		t.Fatalf("tagged %v untagged %v", tagged, untagged)
	}
}

func TestVLANRefusals(t *testing.T) {
	s, n, ids := demo(t)

	for _, tc := range []struct {
		name string
		req  map[string]any
		want string
	}{
		{"vid", request(ids, "core1", "e5", "core2", "e5", 4095), "1 to 4094"},
		{"port", request(ids, "core1", "e99", "core2", "e5", 10), "no port"},
		{"same", request(ids, "core1", "e5", "core1", "e5", 10), "same port"},
	} {
		if body := post(t, s, "/api/vlan/plan", tc.req, nil, 400); !strings.Contains(body, tc.want) {
			t.Errorf("%s: got %s, want %q", tc.name, body, tc.want)
		}
	}

	// A routed port must not be pulled into a bridge.
	dev(n, "core1").SetConfig("e5", map[string]any{
		"ietf-ip:ipv4": map[string]any{"address": []any{map[string]any{"ip": "10.0.0.1", "prefix-length": 24}}},
	})
	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", request(ids, "core1", "e5", "core2", "e5", 10), &plan, 200)
	if plan.OK || !strings.Contains(plan.Devices[0].Error, "IP address") {
		t.Fatalf("routed port accepted: %+v", plan.Devices[0])
	}

	// A bridge without VLANs starts filtering, and that is worth a
	// warning because the other ports go quiet.
	d := dev(n, "core2")
	d.SetConfig("br0", map[string]any{"type": "infix-if-type:bridge"})
	d.SetConfig("e8", map[string]any{"infix-interfaces:bridge-port": map[string]any{"bridge": "br0"}})
	post(t, s, "/api/vlan/plan", request(ids, "core2", "e5", "core2", "e6", 10), &plan, 200)
	if !plan.OK || len(plan.Devices[0].Warnings) != 1 || !strings.Contains(plan.Devices[0].Warnings[0], "e8") {
		t.Fatalf("no filtering warning: %+v", plan.Devices[0])
	}
}
