package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/vlan"
)

// demo returns a server with all six demo switches added, and the node
// ID of each switch by name.
func demo(t *testing.T) (*server.Server, *sim.Network, map[string]string) {
	t.Helper()
	return serve(t, sim.Demo())
}

// serve is demo for a network of the test's own.
func serve(t *testing.T, n *sim.Network) (*server.Server, *sim.Network, map[string]string) {
	t.Helper()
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

// request asks for a VLAN on the shortest path between two ports, which
// is what most of the tests are about. redundant is the same without
// that limit, the way the UI asks by default.
func request(ids map[string]string, a, ap, b, bp string, vid int) map[string]any {
	r := redundant(ids, a, ap, b, bp, vid)
	r["shortest"] = true
	return r
}

func redundant(ids map[string]string, a, ap, b, bp string, vid int) map[string]any {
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
	// The order the ports were added in says nothing.
	for _, list := range [][]any{tagged, untagged} {
		sort.Slice(list, func(i, j int) bool { return list[i].(string) < list[j].(string) })
	}
	return
}

// stp reports whether br0 on a fake switch runs spanning tree.
func stp(d *sim.Device) bool {
	br, _ := d.Config("br0")["infix-interfaces:bridge"].(map[string]any)
	return br["stp"] != nil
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
		"dist1":   {[]any{"e2", "e3"}, nil},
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
	// One way only, so there is no loop and no need for spanning tree.
	if stp(dev(n, "dist1")) {
		t.Error("spanning tree was turned on for a VLAN without redundant links")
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
	follow(t, s, &g)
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

// A radio link that closes a ring is no way for a VLAN when it is a
// station on an access point. That it is left out is said, since the
// map shows a ring.
func TestVLANWayOverRadioLeftOut(t *testing.T) {
	n := sim.Demo()
	n.Wifi(n.Devices[4], n.Devices[5], "backhaul")
	s, _, ids := serve(t, n)

	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", redundant(ids, "access1", "e5", "access2", "e6", 10), &plan, 200)
	if !plan.OK || len(plan.Links) != 6 {
		t.Fatalf("plan: ok %v, %d links, want the six cables", plan.OK, len(plan.Links))
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "radio link between access1 and access2") {
		t.Errorf("warnings: %v", plan.Warnings)
	}
	// Nobody asked for the other ways when only the shortest is wanted.
	var short vlan.Plan
	post(t, s, "/api/vlan/plan", request(ids, "access1", "e5", "access2", "e6", 10), &short, 200)
	if len(short.Warnings) != 0 {
		t.Errorf("warnings for the shortest path: %v", short.Warnings)
	}
}

// A mesh radio is a bridge port like any other, so a mesh link carries
// the VLAN.
func TestVLANOverMesh(t *testing.T) {
	n := sim.Demo()
	n.Mesh(n.Devices[4], n.Devices[5], "backbone")
	s, n, ids := serve(t, n)

	var plan vlan.Plan
	req := redundant(ids, "access1", "e5", "access2", "e6", 10)
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if !plan.OK || len(plan.Links) != 7 || len(plan.Warnings) != 0 {
		t.Fatalf("plan: ok %v, %d links, warnings %v, want seven links with the mesh", plan.OK, len(plan.Links), plan.Warnings)
	}
	post(t, s, "/api/vlan/apply", req, nil, 200)
	for _, name := range []string{"access1", "access2"} {
		if tagged, _ := vlanOf(dev(n, name), 10); !reflect.DeepEqual(tagged, []any{"e1", "mesh0"}) {
			t.Errorf("%s: tagged %v, want e1 and mesh0", name, tagged)
		}
	}
}

// Three switches that all hear each other on a mesh look like a ring on
// the map. To their bridges it is no loop, each has the one mesh port,
// so spanning tree is left alone.
func TestVLANOnMeshRingIsNoLoop(t *testing.T) {
	n := sim.New()
	a, b, c := n.Add("a", 4), n.Add("b", 4), n.Add("c", 4)
	n.Mesh(a, b, "backbone")
	n.Mesh(b, c, "backbone")
	n.Mesh(c, a, "backbone")
	s, n, ids := serve(t, n)

	var plan vlan.Plan
	req := redundant(ids, "a", "e1", "c", "e1", 10)
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if !plan.OK || len(plan.Links) != 3 {
		t.Fatalf("plan: %+v", plan)
	}
	post(t, s, "/api/vlan/apply", req, nil, 200)
	for _, name := range []string{"a", "b", "c"} {
		if stp(dev(n, name)) {
			t.Errorf("%s runs spanning tree, and the mesh is no loop", name)
		}
		if tagged, _ := vlanOf(dev(n, name), 10); !reflect.DeepEqual(tagged, []any{"mesh0"}) {
			t.Errorf("%s: tagged %v, want mesh0", name, tagged)
		}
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
	follow(t, s, &g)
	ids := map[string]string{}
	for _, node := range g.Nodes {
		if node.Managed {
			ids[node.Label] = node.ID
		}
	}
	if len(ids) != 10 || len(g.Nodes) != 18 {
		t.Fatalf("got %d devices and %d nodes, want 10 and 18 with the hosts and the phones", len(ids), len(g.Nodes))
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

// The demo network has a ring: core1, core2, dist2, dist1. A VLAN from
// access1 to access2 can go straight from dist1 to dist2, or around
// over the two cores. Which way forwards is up to spanning tree, so
// every link of the ring gets the VLAN, and the cores are configured
// though the shortest path does not touch them.
func TestVLANOnRedundantLinks(t *testing.T) {
	s, n, ids := demo(t)
	req := redundant(ids, "access1", "e5", "access2", "e6", 10)

	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if !plan.OK || len(plan.Devices) != 6 || len(plan.Links) != 6 || len(plan.Warnings) != 0 {
		t.Fatalf("plan: ok %v, %d devices, %d links, warnings %v", plan.OK, len(plan.Devices), len(plan.Links), plan.Warnings)
	}
	if plan.Devices[0].Label != "access1" {
		t.Errorf("the plan starts with %s, not the first end", plan.Devices[0].Label)
	}
	post(t, s, "/api/vlan/apply", req, nil, 200)

	want := map[string]struct{ tagged, untagged []any }{
		"access1": {[]any{"e1"}, []any{"e5"}},
		"dist1":   {[]any{"e1", "e2", "e3"}, nil},
		"dist2":   {[]any{"e1", "e2", "e3"}, nil},
		"core1":   {[]any{"e1", "e2"}, nil},
		"core2":   {[]any{"e1", "e2"}, nil},
		"access2": {[]any{"e1"}, []any{"e6"}},
	}
	for name, w := range want {
		tagged, untagged := vlanOf(dev(n, name), 10)
		if !reflect.DeepEqual(tagged, w.tagged) || !reflect.DeepEqual(untagged, w.untagged) {
			t.Errorf("%s: tagged %v untagged %v, want %v %v", name, tagged, untagged, w.tagged, w.untagged)
		}
		// The ring is a loop. Without spanning tree on every switch
		// of it, one broadcast frame would go around forever.
		if !stp(dev(n, name)) {
			t.Errorf("%s does not run spanning tree on a VLAN with a loop in it", name)
		}
	}
	// Doing it again has nothing left to do, spanning tree included.
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	for _, d := range plan.Devices {
		if len(d.Changes) != 0 {
			t.Errorf("%s: second plan still has changes %v", d.Label, d.Changes)
		}
	}

	// Two ends on the ring itself: the branches to the access switches
	// lead nowhere between them and are left alone.
	post(t, s, "/api/vlan/plan", redundant(ids, "core1", "e5", "dist2", "e5", 20), &plan, 200)
	var names []string
	for _, d := range plan.Devices {
		names = append(names, d.Label)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, []string{"core1", "core2", "dist1", "dist2"}) {
		t.Errorf("ring only: %v", names)
	}
}

// A second cable between two switches is a redundant link too.
func TestVLANOnParallelLinks(t *testing.T) {
	n := sim.Demo()
	n.Link(dev(n, "dist1"), "e4", dev(n, "access1"), "e2")
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	ids := map[string]string{}
	for _, d := range n.Devices {
		pd, _ := proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: sim.Pass})
		ids[d.Name] = pd.ID
	}
	s := server.New(proj, fstest.MapFS{})
	s.ProbeAll(t.Context())

	post(t, s, "/api/vlan/apply", redundant(ids, "access1", "e5", "dist1", "e5", 30), nil, 200)
	for name, ports := range map[string][]any{"access1": {"e1", "e2"}, "dist1": {"e3", "e4"}} {
		if tagged, _ := vlanOf(dev(n, name), 30); !reflect.DeepEqual(tagged, ports) {
			t.Errorf("%s: tagged %v, want %v", name, tagged, ports)
		}
	}
	if !stp(dev(n, "access1")) || !stp(dev(n, "dist1")) {
		t.Error("two cables between two switches are a loop, and spanning tree is not on")
	}
	// And the rest of the network is not on any way between them.
	if dev(n, "dist2").Config("br0") != nil || dev(n, "core1").Config("br0") != nil {
		t.Error("a switch that is not between the ends was touched")
	}

	// Asked for the shortest path only, one of the two cables is used.
	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", request(ids, "access1", "e6", "dist1", "e6", 31), &plan, 200)
	if len(plan.Links) != 1 {
		t.Errorf("shortest path uses %d links, want 1", len(plan.Links))
	}
}

// A switch can take a change into its configuration, answer that all
// went well, and not put it into effect. That is not an applied change.
// It is found by looking at what the switch does afterwards, and the
// switches after it are left alone.
func TestVLANNotPutIntoEffect(t *testing.T) {
	defer func(d time.Duration) { vlan.VerifyWait = d }(vlan.VerifyWait)
	vlan.VerifyWait = 200 * time.Millisecond
	s, n, ids := demo(t)
	dev(n, "dist1").StuckDataplane = true

	var res struct {
		Results []vlan.Outcome `json:"results"`
	}
	post(t, s, "/api/vlan/apply", request(ids, "access1", "e5", "access2", "e6", 10), &res, 200)
	status := map[string]string{}
	for _, o := range res.Results {
		status[o.Label] = o.Status
		if o.Label == "dist1" && !strings.Contains(o.Error, "did not put it into effect") {
			t.Errorf("dist1: %+v", o)
		}
	}
	want := map[string]string{"access1": "applied", "dist1": "failed", "dist2": "skipped", "access2": "skipped"}
	if !reflect.DeepEqual(status, want) {
		t.Fatalf("outcomes %v, want %v", status, want)
	}
}

// A VLAN with redundant links over bridges that already have VLANs and
// no spanning tree: spanning tree is turned on for them. Whether a
// switch can do that is found out by asking it afterwards, not guessed.
func TestVLANLoopOnBridgeWithoutSTP(t *testing.T) {
	defer func(d time.Duration) { vlan.VerifyWait = d }(vlan.VerifyWait)
	vlan.VerifyWait = 200 * time.Millisecond
	s, n, ids := demo(t)
	// The ring switches get a bridge with a VLAN, without spanning
	// tree, by a VLAN on the shortest path.
	post(t, s, "/api/vlan/apply", request(ids, "dist1", "e5", "dist2", "e5", 40), nil, 200)
	if stp(dev(n, "dist1")) {
		t.Fatal("spanning tree is on before there is a loop")
	}

	req := redundant(ids, "dist1", "e6", "dist2", "e6", 41)
	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if !plan.OK {
		t.Fatalf("refused: %+v", plan.Devices[0])
	}
	for _, d := range plan.Devices {
		// A bridge that is there already has ports in use, and they
		// are disturbed for a moment. That is worth saying.
		if d.Label == "dist1" && (len(d.Warnings) == 0 || !strings.Contains(strings.Join(d.Changes, " "), "turn on spanning tree")) {
			t.Errorf("dist1: changes %v, warnings %v", d.Changes, d.Warnings)
		}
	}
	var res struct {
		Results []vlan.Outcome `json:"results"`
	}
	post(t, s, "/api/vlan/apply", req, &res, 200)
	for _, o := range res.Results {
		if o.Status != "applied" {
			t.Errorf("%s: %+v", o.Label, o)
		}
	}
	for _, name := range []string{"dist1", "dist2", "core1", "core2"} {
		if !stp(dev(n, name)) {
			t.Errorf("%s does not run spanning tree", name)
		}
	}

	// A switch that takes the change and does not act on it is caught.
	s, n, ids = demo(t)
	post(t, s, "/api/vlan/apply", request(ids, "dist1", "e5", "dist2", "e5", 40), nil, 200)
	dev(n, "dist1").StuckDataplane = true
	post(t, s, "/api/vlan/apply", redundant(ids, "dist1", "e5", "dist2", "e5", 40), &res, 200)
	if o := res.Results[0]; o.Label != "dist1" || o.Status != "failed" || !strings.Contains(o.Error, "did not put it into effect") {
		t.Errorf("stuck switch: %+v", o)
	}
}

// A page that is closed while a VLAN is being applied does not leave
// the VLAN on some of the switches and not on the rest.
func TestVLANAppliedThoughPageIsClosed(t *testing.T) {
	s, n, ids := demo(t)
	ctx, closed := context.WithCancel(t.Context())
	// The page goes away as the first switch is being written.
	dev(n, "access1").OnWrite = closed
	dev(n, "dist1").OnWrite = closed

	raw, _ := json.Marshal(request(ids, "access1", "e5", "access2", "e6", 10))
	req := httptest.NewRequest("POST", "/api/vlan/apply", bytes.NewReader(raw)).WithContext(ctx)
	s.ServeHTTP(httptest.NewRecorder(), req)
	if ctx.Err() == nil {
		t.Fatal("the request was never cancelled, the test proves nothing")
	}
	for _, name := range []string{"access1", "dist1", "dist2", "access2"} {
		if tagged, untagged := vlanOf(dev(n, name), 10); len(tagged)+len(untagged) == 0 {
			t.Errorf("%s did not get the VLAN", name)
		}
	}
}

// A switch that is reached on an address on a bridge without VLAN
// filtering is cut off when a plan turns filtering on. The plan says
// so, and is not applied until that is confirmed.
func TestVLANThatCutsTheToolOff(t *testing.T) {
	s, n, ids := demo(t)
	req := request(ids, "access1", "e5", "access2", "e6", 10)

	var plan vlan.Plan
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if plan.Dangerous {
		t.Fatalf("dangerous with no bridge there yet: %+v", plan)
	}
	var uplink string
	for _, d := range plan.Devices {
		if d.Label == "access1" {
			uplink = d.Tagged[0]
		}
	}

	// access1 gets a plain bridge over its uplink and the access port,
	// with the address the tool reaches it on.
	a1 := dev(n, "access1")
	c := restconf.New(a1.Address(), sim.User, sim.Pass, false)
	err := c.Patch(t.Context(), "/data/ietf-interfaces:interfaces", map[string]any{
		"ietf-interfaces:interfaces": map[string]any{"interface": []any{
			map[string]any{"name": "br0", "type": "infix-if-type:bridge",
				"ietf-ip:ipv4": map[string]any{"address": []any{map[string]any{"ip": "127.0.0.1", "prefix-length": 8}}}},
			map[string]any{"name": uplink, "infix-interfaces:bridge-port": map[string]any{"bridge": "br0"}},
			map[string]any{"name": "e5", "infix-interfaces:bridge-port": map[string]any{"bridge": "br0"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	post(t, s, "/api/refresh", nil, nil, 200)

	plan = vlan.Plan{}
	post(t, s, "/api/vlan/plan", req, &plan, 200)
	if !plan.Dangerous {
		t.Fatalf("the plan is not marked: %+v", plan.Devices[0])
	}
	for _, d := range plan.Devices {
		if want := d.Label == "access1"; d.Dangerous != want || d.FilterOn != want {
			t.Errorf("%s: dangerous %v, filter on %v, warnings %q", d.Label, d.Dangerous, d.FilterOn, d.Warnings)
		}
		if d.Label == "access1" && !strings.Contains(strings.Join(d.Warnings, " "), "Untagged traffic then stops on "+uplink) {
			t.Errorf("the uplink is not in the warning: %q", d.Warnings)
		}
	}

	post(t, s, "/api/vlan/apply", req, nil, 409)
	if tagged, untagged := vlanOf(dev(n, "dist1"), 10); len(tagged)+len(untagged) != 0 {
		t.Fatal("an unconfirmed plan was written")
	}
	req["confirm"] = true
	post(t, s, "/api/vlan/apply", req, nil, 200)
	if tagged, _ := vlanOf(a1, 10); len(tagged) == 0 {
		t.Fatal("the confirmed plan was not written")
	}
}
