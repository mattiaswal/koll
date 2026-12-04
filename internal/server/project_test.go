package server_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

// With a project password the logins are saved, and one password at
// the next start does for all the devices.
func TestProjectPassword(t *testing.T) {
	project.KDFTime, project.KDFMemory = 1, 64
	n := sim.Demo()
	n.Devices[3].Password = "other" // dist2
	n.Start()
	defer n.Close()

	file := filepath.Join(t.TempDir(), "net.json")
	type reply struct {
		Nodes   []struct{ ID, Label, Error string }
		Locked  []string
		Project server.ProjectState
	}
	var r reply
	var s *server.Server
	call := func(path string, body any, want int) {
		t.Helper()
		raw, _ := json.Marshal(body)
		method := "POST"
		if body == nil {
			method = "GET"
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(raw)))
		if rec.Code != want {
			t.Fatalf("%s: status %d, want %d: %s", path, rec.Code, want, rec.Body)
		}
		r = reply{}
		json.Unmarshal(rec.Body.Bytes(), &r)
	}
	start := func() {
		t.Helper()
		proj, err := project.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		s = server.New(proj, fstest.MapFS{})
		s.ProbeAll(t.Context())
	}

	proj, _ := project.Open(file)
	for _, d := range n.Devices {
		proj.Add(project.Device{Address: d.Address()})
	}
	start()
	call("/api/login", map[string]string{"username": sim.User, "password": sim.Pass}, 200)
	if len(r.Locked) != 1 || r.Project.Protected || r.Project.Name != "net" {
		t.Fatalf("before the password: locked %v, project %+v", r.Locked, r.Project)
	}
	call("/api/project/password", map[string]string{"password": "open sesame"}, 200)
	if !r.Project.Protected || r.Project.Sealed {
		t.Fatalf("with a password: %+v", r.Project)
	}
	// A login given after the password was set is saved too.
	call("/api/login", map[string]string{"username": sim.User, "password": "other"}, 200)
	if len(r.Locked) != 0 {
		t.Fatalf("locked: %v", r.Locked)
	}
	if raw, _ := os.ReadFile(file); strings.Contains(string(raw), sim.Pass) || strings.Contains(string(raw), "other") {
		t.Fatalf("a password in the file:\n%s", raw)
	}

	start()
	call("/api/topology", nil, 200)
	if len(r.Locked) != 6 || !r.Project.Sealed {
		t.Fatalf("after a start: locked %v, project %+v", r.Locked, r.Project)
	}
	call("/api/project/unlock", map[string]string{"password": "sesame"}, 403)
	call("/api/project/unlock", map[string]string{"password": "open sesame"}, 200)
	if len(r.Locked) != 0 || r.Project.Sealed {
		t.Fatalf("unlocked: locked %v, project %+v", r.Locked, r.Project)
	}
	// The devices are read after the answer. One that has not been
	// read yet is known by its address only.
	unread := func() (n int) {
		for _, node := range r.Nodes {
			if strings.Contains(node.Label, "127.0.0.1") {
				n++
			}
		}
		return n
	}
	for deadline := time.Now().Add(10 * time.Second); unread() > 0; call("/api/topology", nil, 200) {
		if time.Now().After(deadline) {
			t.Fatalf("%d devices not read with the saved logins", unread())
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, node := range r.Nodes {
		if node.Error != "" {
			t.Errorf("%s: %s", node.Label, node.Error)
		}
	}

	// Without the password the logins are asked for again.
	call("/api/project/password", map[string]string{"password": ""}, 200)
	start()
	call("/api/topology", nil, 200)
	if len(r.Locked) != 6 || r.Project.Protected {
		t.Fatalf("after the password was removed: locked %v, project %+v", r.Locked, r.Project)
	}

	// A project that is only in memory has nowhere to save them.
	mem, _ := project.Open("")
	s = server.New(mem, fstest.MapFS{})
	call("/api/project/password", map[string]string{"password": "x"}, 409)
}
