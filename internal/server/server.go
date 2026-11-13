// Package server is the HTTP API used by the web UI.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/topology"
	"github.com/mattiaswal/koll/internal/vlan"
)

type probe struct {
	info *device.Info
	err  string
}

type Server struct {
	proj *project.Project
	mux  *http.ServeMux

	mu     sync.Mutex
	probes map[string]probe
}

// New returns the API handler. ui is the built web frontend.
func New(proj *project.Project, ui fs.FS) *Server {
	s := &Server{proj: proj, mux: http.NewServeMux(), probes: map[string]probe{}}
	s.mux.HandleFunc("GET /api/topology", s.getTopology)
	s.mux.HandleFunc("POST /api/refresh", s.refresh)
	s.mux.HandleFunc("POST /api/devices", s.addDevice)
	s.mux.HandleFunc("DELETE /api/devices/{id}", s.removeDevice)
	s.mux.HandleFunc("PUT /api/layout", s.putLayout)
	s.mux.HandleFunc("POST /api/vlan/plan", s.planVLAN)
	s.mux.HandleFunc("POST /api/vlan/apply", s.applyVLAN)
	s.mux.Handle("/", http.FileServerFS(ui))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// ProbeAll reads every device in the project, in parallel.
func (s *Server) ProbeAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range s.proj.Devices() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.probe(ctx, d)
		}()
	}
	wg.Wait()
}

func (s *Server) probe(ctx context.Context, d project.Device) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var p probe
	info, err := device.Probe(ctx, restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS))
	if err != nil {
		p.err = err.Error()
	} else {
		p.info = info
	}
	s.mu.Lock()
	s.probes[d.ID] = p
	s.mu.Unlock()
}

type topologyReply struct {
	*topology.Graph
	Layout map[string]project.Pos `json:"layout"`
}

func (s *Server) topology() topologyReply {
	var devs []topology.Device
	s.mu.Lock()
	for _, d := range s.proj.Devices() {
		p := s.probes[d.ID]
		devs = append(devs, topology.Device{ID: d.ID, Address: d.Address, Info: p.info, Error: p.err})
	}
	s.mu.Unlock()
	return topologyReply{topology.Build(devs), s.proj.Layout()}
}

func (s *Server) getTopology(w http.ResponseWriter, r *http.Request) {
	reply(w, s.topology())
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	s.ProbeAll(r.Context())
	reply(w, s.topology())
}

func (s *Server) addDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address  string `json:"address"`
		Username string `json:"username"`
		Password string `json:"password"`
		// Like names a device to copy credentials from, for adding a
		// neighbor found through LLDP.
		Like string `json:"like"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	d := project.Device{
		Address:  strings.TrimSpace(req.Address),
		Username: req.Username,
		Password: req.Password,
	}
	if d.Address == "" {
		fail(w, http.StatusBadRequest, "address is required")
		return
	}
	if req.Like != "" {
		src, ok := s.proj.Device(req.Like)
		if !ok {
			fail(w, http.StatusBadRequest, "no device "+req.Like)
			return
		}
		d.Username, d.Password, d.VerifyTLS = src.Username, src.Password, src.VerifyTLS
	}
	d, err := s.proj.Add(d)
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	s.probe(r.Context(), d)
	reply(w, s.topology())
}

func (s *Server) removeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.proj.Remove(id); err != nil {
		fail(w, http.StatusNotFound, err.Error())
		return
	}
	s.mu.Lock()
	delete(s.probes, id)
	s.mu.Unlock()
	reply(w, s.topology())
}

func (s *Server) putLayout(w http.ResponseWriter, r *http.Request) {
	var pos map[string]project.Pos
	if err := json.NewDecoder(r.Body).Decode(&pos); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.proj.SetLayout(pos); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) dial(node string) (*restconf.Client, error) {
	d, ok := s.proj.Device(node)
	if !ok {
		return nil, fmt.Errorf("no device %s", node)
	}
	c := restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS)
	return c, nil
}

func (s *Server) planVLAN(w http.ResponseWriter, r *http.Request) {
	var req vlan.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := vlan.Make(r.Context(), s.topology().Graph, req, s.dial)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply(w, p)
}

// applyVLAN plans again from what the switches have now, so a preview
// that has gone stale is never written.
func (s *Server) applyVLAN(w http.ResponseWriter, r *http.Request) {
	var req struct {
		vlan.Request
		Save bool `json:"save"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := vlan.Make(r.Context(), s.topology().Graph, req.Request, s.dial)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if !p.OK {
		fail(w, http.StatusConflict, "the plan has errors, nothing was applied")
		return
	}
	reply(w, map[string]any{"plan": p, "results": vlan.Apply(r.Context(), p, s.dial, req.Save)})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
