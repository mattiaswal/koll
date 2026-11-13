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

// Walk the demo network from one seed device by adding each LLDP
// neighbor, the way the UI does.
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
	for range n.Devices {
		for _, node := range g.Nodes {
			if !node.Managed {
				g = call(t, s, "POST", "/api/devices", map[string]string{"address": node.Address, "like": "d1"}, 200)
				break
			}
		}
	}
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
