package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

type graph struct {
	Nodes []struct {
		ID        string   `json:"id"`
		Label     string   `json:"label"`
		Managed   bool     `json:"managed"`
		Address   string   `json:"address"`
		Addresses []string `json:"addresses"`
		Error     string   `json:"error"`
	} `json:"nodes"`
	Links  []json.RawMessage      `json:"links"`
	Layout map[string]project.Pos `json:"layout"`
}

func call(t *testing.T, h http.Handler, method, path string, body any, want int) graph {
	t.Helper()
	raw, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(raw)))
	if rec.Code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, want, rec.Body)
	}
	var g graph
	json.Unmarshal(rec.Body.Bytes(), &g)
	return g
}

// Adding one seed device brings in the whole demo network, because its
// credentials are tried on every neighbor found.
func TestDiscoverByNeighbors(t *testing.T) {
	n := sim.Demo()
	n.Start()
	defer n.Close()

	file := filepath.Join(t.TempDir(), "net.json")
	proj, err := project.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(proj, fstest.MapFS{})

	g := call(t, s, "POST", "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": sim.Pass,
	}, 200)
	if len(g.Nodes) != 6 || len(g.Links) != 6 {
		t.Fatalf("got %d nodes and %d links, want 6 and 6", len(g.Nodes), len(g.Links))
	}
	for _, node := range g.Nodes {
		if !node.Managed || node.Error != "" {
			t.Fatalf("node not read: %+v", node)
		}
	}

	call(t, s, "POST", "/api/devices", map[string]string{"address": n.Devices[0].Address(), "username": sim.User}, 409)
	call(t, s, "PUT", "/api/layout", map[string]project.Pos{"d1": {X: 10, Y: 20}}, 204)
	g = call(t, s, "DELETE", "/api/devices/d6", nil, 200)
	if len(g.Nodes) != 6 || g.Layout["d1"].Y != 20 {
		t.Fatalf("after delete: %+v", g)
	}
	// A removed device stays out until someone adds a device again.
	if g = call(t, s, "POST", "/api/refresh", nil, 200); len(proj.Devices()) != 5 {
		t.Fatalf("refresh added a device back: %+v", g)
	}
	for _, node := range g.Nodes {
		if !node.Managed {
			g = call(t, s, "POST", "/api/devices", map[string]string{"address": node.Address, "like": "d1"}, 200)
			break
		}
	}
	if len(proj.Devices()) != 6 {
		t.Fatalf("manual add of a neighbor failed: %+v", g)
	}
	call(t, s, "DELETE", "/api/devices/d7", nil, 200)

	// The project file must bring the same inventory back.
	proj, err = project.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Devices()) != 5 || proj.Layout()["d1"].X != 10 {
		t.Fatalf("reloaded project is wrong: %+v", proj.Devices())
	}
}

func TestBadCredentials(t *testing.T) {
	n := sim.Demo()
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	s := server.New(proj, fstest.MapFS{})
	g := call(t, s, "POST", "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": "wrong",
	}, 200)
	if len(g.Nodes) != 1 || g.Nodes[0].Error == "" {
		t.Fatalf("want one node with an error, got %+v", g.Nodes)
	}
}

// A switch with another password is left unmanaged, and so is what
// only it can see.
func TestSpreadStopsAtOtherCredentials(t *testing.T) {
	n := sim.Demo()
	n.Devices[3].Password = "other" // dist2, the only way to access2
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	s := server.New(proj, fstest.MapFS{})
	g := call(t, s, "POST", "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": sim.Pass,
	}, 200)
	managed := 0
	for _, node := range g.Nodes {
		if node.Managed {
			managed++
		}
	}
	// core1, core2, dist1 and access1 answer. dist2 shows up dashed.
	if managed != 4 || len(g.Nodes) != 5 {
		t.Fatalf("got %d managed of %d nodes, want 4 of 5", managed, len(g.Nodes))
	}
}

// A neighbor that advertises an address with no way to it is still
// found, on another of its addresses. That goes for finding it from a
// neighbor and for adding it by hand from the map.
func TestSpreadTriesEveryAddress(t *testing.T) {
	n := sim.Demo()
	n.Devices[3].Advertise = []string{"127.0.0.1:1"} // dist2, the only way to access2
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	s := server.New(proj, fstest.MapFS{})
	g := call(t, s, "POST", "/api/devices", map[string]string{
		"address": n.Devices[0].Address(), "username": sim.User, "password": sim.Pass,
	}, 200)
	for _, node := range g.Nodes {
		if !node.Managed || node.Error != "" {
			t.Fatalf("not found on its other address: %+v", node)
		}
	}
	if len(g.Nodes) != 6 {
		t.Fatalf("got %d nodes, want 6", len(g.Nodes))
	}

	var dist2 string
	for _, node := range g.Nodes {
		if node.Label == "dist2" {
			dist2 = node.ID
		}
	}
	g = call(t, s, "DELETE", "/api/devices/"+dist2, nil, 200)
	for _, node := range g.Nodes {
		if node.Label != "dist2" {
			continue
		}
		if node.Managed || node.Address != "127.0.0.1:1" || len(node.Addresses) != 2 {
			t.Fatalf("dist2 after removal: %+v", node)
		}
		g = call(t, s, "POST", "/api/devices", map[string]string{"address": node.Address, "like": "d1"}, 200)
	}
	for _, node := range g.Nodes {
		if node.Label == "dist2" && (!node.Managed || node.Error != "" || node.Address != n.Devices[3].Address()) {
			t.Fatalf("dist2 added by hand: %+v", node)
		}
	}
}

// The project file keeps the devices and not their logins. A tool
// that is started on it asks for the login, and one login opens every
// device that takes it.
func TestLoginIsAskedForAndNotStored(t *testing.T) {
	n := sim.Demo()
	n.Devices[3].Password = "other" // dist2
	n.Start()
	defer n.Close()

	file := filepath.Join(t.TempDir(), "net.json")
	proj, _ := project.Open(file)
	for _, d := range n.Devices {
		pass := sim.Pass
		if d.Password != "" {
			pass = d.Password
		}
		if _, err := proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: pass}); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := os.ReadFile(file)
	if strings.Contains(string(raw), sim.Pass) || strings.Contains(string(raw), "other") || strings.Contains(string(raw), `"username"`) {
		t.Fatalf("the file holds a login:\n%s", raw)
	}

	// Started again, on the same file.
	proj, err := project.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(proj, fstest.MapFS{})
	s.ProbeAll(t.Context())
	type reply struct {
		Nodes []struct {
			ID, Label, Error string
		}
		Locked []string
	}
	var r reply
	get := func(method, path string, body any, want int) {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(raw)))
		if rec.Code != want {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		r = reply{}
		json.Unmarshal(rec.Body.Bytes(), &r)
	}
	get("GET", "/api/topology", nil, 200)
	if len(r.Locked) != 6 {
		t.Fatalf("before login: %d devices want one, want all 6", len(r.Locked))
	}

	get("POST", "/api/login", map[string]string{"username": sim.User, "password": "wrong"}, 200)
	if len(r.Locked) != 6 {
		t.Fatalf("after a wrong login: %d devices want one, want all 6", len(r.Locked))
	}
	get("POST", "/api/login", map[string]string{"username": sim.User, "password": sim.Pass}, 200)
	if len(r.Locked) != 1 {
		t.Fatalf("after login: %v want one, want only dist2", r.Locked)
	}
	for _, node := range r.Nodes {
		if (node.ID == r.Locked[0]) != (node.Error != "") {
			t.Fatalf("%s: error %q", node.Label, node.Error)
		}
	}
	// The next login is for what is left. The others keep theirs.
	get("POST", "/api/login", map[string]string{"username": sim.User, "password": "other"}, 200)
	if len(r.Locked) != 0 {
		t.Fatalf("after the second login: %v still want one", r.Locked)
	}
	get("POST", "/api/refresh", nil, 200)
	for _, node := range r.Nodes {
		if node.Error != "" {
			t.Fatalf("%s: %s", node.Label, node.Error)
		}
	}
	get("POST", "/api/login", map[string]string{"password": sim.Pass}, 400)
}

// A file from before, with logins in it, is written again without.
func TestLoginsAreTakenOutOfAnOldFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "net.json")
	os.WriteFile(file, []byte(`{"nextId":2,"devices":[{"id":"d1","address":"192.0.2.1","username":"admin","password":"secret"}]}`), 0o600)
	proj, err := project.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "admin") {
		t.Fatalf("still there:\n%s", raw)
	}
	if d := proj.Devices(); len(d) != 1 || d[0].Address != "192.0.2.1" || d[0].Password != "" {
		t.Fatalf("devices: %+v", d)
	}
}
