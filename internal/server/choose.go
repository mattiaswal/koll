package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/mattiaswal/koll/internal/project"
)

// proj is the project that is open. Before one is picked, see Choose,
// it is an empty one that is not kept anywhere.
func (s *Server) proj() *project.Project { return s.cur.Load() }

// Choose makes the page ask which project to open, among the project
// files in dir, before anything else. The project the server was made
// with is used until then, and should be an empty one without a file.
func (s *Server) Choose(dir string) {
	s.opening.Lock()
	s.projects = dir
	s.opening.Unlock()
}

// ProjectFile is a project the user can pick.
type ProjectFile struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
	Devices   int    `json:"devices"`
}

// projectName is what a project may be called. It becomes a file name,
// so it has nothing in it that leads out of the directory.
var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	s.opening.Lock()
	dir := s.projects
	s.opening.Unlock()
	if dir == "" {
		fail(w, http.StatusNotFound, "the project was given when Koll was started")
		return
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	slices.Sort(files)
	out := []ProjectFile{}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		// A file that is not a project is not offered.
		if protected, devices, err := project.Peek(f); err == nil && projectName.MatchString(name) {
			out = append(out, ProjectFile{Name: name, Protected: protected, Devices: devices})
		}
	}
	reply(w, map[string]any{"projects": out})
}

// openProject opens the project the user picked, or makes a new one.
// It is done once. The devices of two projects have the same numbers,
// so what is known of one must not be around when the other is open.
func (s *Server) openProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Create bool   `json:"create"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !s.open(w, req.Name, req.Create) {
		return
	}
	// Not waited for. A project with a password has no logins to
	// read its devices with until the password is given.
	go s.ProbeAll(writing(r))
	s.changed()
	reply(w, s.topology())
}

// open does what openProject says, and answers itself when it cannot.
func (s *Server) open(w http.ResponseWriter, name string, create bool) bool {
	s.opening.Lock()
	defer s.opening.Unlock()
	switch {
	case s.projects == "":
		fail(w, http.StatusNotFound, "the project was given when Koll was started")
		return false
	case s.chosen:
		fail(w, http.StatusConflict, "a project is open. Start Koll again to open another")
		return false
	case !projectName.MatchString(name):
		fail(w, http.StatusBadRequest, "a project name is letters, digits, spaces, dots, - and _, and starts with a letter or a digit")
		return false
	}
	path := filepath.Join(s.projects, name+".json")
	var p *project.Project
	var err error
	if create {
		p, err = project.Create(path)
		if errors.Is(err, os.ErrExist) {
			fail(w, http.StatusConflict, "there is a project called "+name+" already")
			return false
		}
	} else if _, err = os.Stat(path); err == nil {
		p, err = project.Open(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		fail(w, http.StatusNotFound, "no project called "+name)
		return false
	}
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return false
	}
	s.cur.Store(p)
	s.chosen = true
	return true
}
