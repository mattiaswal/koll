package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type saveResult struct {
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
	results := make([]saveResult, 0, len(req.Nodes))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, id := range req.Nodes {
		d, ok := s.proj.Device(id)
		if !ok {
			fail(w, http.StatusBadRequest, "no device "+id)
			return
		}
		res := saveResult{ID: id, Label: d.Address}
		s.mu.Lock()
		if p := s.probes[id]; p.info != nil && p.info.Hostname != "" {
			res.Label = p.info.Hostname
		}
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
			defer cancel()
			if err := s.client(d).CopyDatastore(ctx, "running", "startup"); err != nil {
				res.Error = err.Error()
			}
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	s.ProbeAll(r.Context())
	reply(w, map[string]any{"results": results, "topology": s.topology()})
}
