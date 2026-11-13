package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

type graph struct {
	Nodes []struct {
		ID      string `json:"id"`
		Managed bool   `json:"managed"`
		Address string `json:"address"`
		Error   string `json:"error"`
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

	call(t, s, "POST", "/api/devices", map[string]string{"address": n.Devices[0].Address()}, 409)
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
