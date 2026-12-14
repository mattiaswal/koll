package server

import (
	"context"
	"encoding/json"
	"github.com/mattiaswal/koll/internal/project"
	"net/http"
	"sync"
	"time"
)

// SaveResult is how saving to startup went on one device.
type SaveResult struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Error string `json:"error,omitempty"`
}

// saveConfig copies running to startup on the devices asked for, and
// answers with how it went and with the topology read again after.
func (s *Server) saveConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nodes []string `json:"nodes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	// All of them are looked up before any is saved. A device that is
	// gone, removed in another tab, must not get the request refused
	// with saves on the others already under way.
	devs := make([]project.Device, len(req.Nodes))
	for i, id := range req.Nodes {
		d, ok := s.proj().Device(id)
		if !ok {
			fail(w, http.StatusBadRequest, "no device "+id)
			return
		}
		devs[i] = d
	}
	results := make([]SaveResult, len(devs))
	var wg sync.WaitGroup
	for i, d := range devs {
		s.mu.Lock()
		results[i] = SaveResult{ID: d.ID, Label: labelOf(d, s.probes[d.ID].info)}
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(writing(r), 40*time.Second)
			defer cancel()
			if err := s.client(d).CopyDatastore(ctx, "running", "startup"); err != nil {
				results[i].Error = err.Error()
			}
		}()
	}
	wg.Wait()
	s.ProbeAll(writing(r))
	reply(w, map[string]any{"results": results, "topology": s.topology()})
}
