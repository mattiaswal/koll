package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
)

func get(t *testing.T, h http.Handler, path string, out any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != 200 {
		t.Fatalf("GET %s: status %d: %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
}

type chosen struct {
	Project struct {
		Name                      string
		Protected, Sealed, Choose bool
	}
	Nodes []struct{ ID string }
}

// Started without a project, the page is told to ask for one. The
// projects in the directory are offered, and one with a password is
// opened first and unlocked after.
func TestChooseProject(t *testing.T) {
	dir := t.TempDir()
	p, err := project.Create(filepath.Join(dir, "plant.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Add(project.Device{Address: "192.0.2.1", Username: "admin", Password: "s3cret"}); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPassword("open sesame"); err != nil {
		t.Fatal(err)
	}

	empty, _ := project.Open("")
	s := server.New(empty, fstest.MapFS{})
	s.Choose(dir)

	var g chosen
	get(t, s, "/api/topology", &g)
	if !g.Project.Choose || g.Project.Name != "" {
		t.Fatalf("before a project is picked: %+v", g.Project)
	}
	var list struct {
		Projects []server.ProjectFile
	}
	get(t, s, "/api/projects", &list)
	if len(list.Projects) != 1 || list.Projects[0] != (server.ProjectFile{Name: "plant", Protected: true, Devices: 1}) {
		t.Fatalf("projects: %+v", list.Projects)
	}

	post(t, s, "/api/project/open", map[string]any{"name": "../plant"}, nil, http.StatusBadRequest)
	post(t, s, "/api/project/open", map[string]any{"name": "other"}, nil, http.StatusNotFound)
	post(t, s, "/api/project/open", map[string]any{"name": "plant", "create": true}, nil, http.StatusConflict)

	// A field that is left out of the answer would keep what it had.
	g = chosen{}
	post(t, s, "/api/project/open", map[string]any{"name": "plant"}, &g, 200)
	if g.Project.Choose || g.Project.Name != "plant" || !g.Project.Sealed || len(g.Nodes) != 1 {
		t.Fatalf("after it is picked: %+v", g)
	}
	post(t, s, "/api/project/unlock", map[string]any{"password": "wrong"}, nil, http.StatusForbidden)
	g = chosen{}
	post(t, s, "/api/project/unlock", map[string]any{"password": "open sesame"}, &g, 200)
	if g.Project.Sealed {
		t.Fatalf("after the password: %+v", g.Project)
	}
	// Another one is not opened on top of it.
	post(t, s, "/api/project/open", map[string]any{"name": "plant"}, nil, http.StatusConflict)
}

// A new project gets a file at once, so it is there to pick next time.
func TestChooseNewProject(t *testing.T) {
	dir := t.TempDir()
	empty, _ := project.Open("")
	s := server.New(empty, fstest.MapFS{})
	s.Choose(dir)

	var g chosen
	post(t, s, "/api/project/open", map[string]any{"name": "Site 2", "create": true}, &g, 200)
	if g.Project.Choose || g.Project.Name != "Site 2" || g.Project.Protected {
		t.Fatalf("the new project: %+v", g.Project)
	}
	if protected, devices, err := project.Peek(filepath.Join(dir, "Site 2.json")); err != nil || protected || devices != 0 {
		t.Fatalf("its file: %v %d %v", protected, devices, err)
	}
}

// With the project given at the start there is nothing to pick.
func TestProjectGivenIsNotAskedFor(t *testing.T) {
	s, _, _ := demo(t)
	var g chosen
	get(t, s, "/api/topology", &g)
	if g.Project.Choose {
		t.Fatal("asked for a project that was given")
	}
	post(t, s, "/api/project/open", map[string]any{"name": "plant"}, nil, http.StatusNotFound)
}
