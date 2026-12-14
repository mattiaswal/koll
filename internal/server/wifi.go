package server

import (
	"encoding/json"
	"net/http"

	"github.com/mattiaswal/koll/internal/wifi"
)

// makeWifi plans an SSID from what the devices have now, and marks the
// devices the change would cut the tool off from.
func (s *Server) makeWifi(r *http.Request, req wifi.Request) (*wifi.Plan, error) {
	p, err := wifi.Make(r.Context(), s.topology().Graph, req, s.dial)
	if err != nil {
		return nil, err
	}
	for _, dp := range p.Devices {
		if w := s.cutsOff(dp.Node, dp.Label, dp.Bridge, dp.FilterOn); w != "" {
			dp.Dangerous, p.Dangerous = true, true
			dp.Warnings = append(dp.Warnings, w)
		}
	}
	return p, nil
}

func (s *Server) planWifi(w http.ResponseWriter, r *http.Request) {
	var req wifi.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.makeWifi(r, req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply(w, p)
}

// applyWifi plans again from what the devices have now, so a preview
// that has gone stale is never written.
func (s *Server) applyWifi(w http.ResponseWriter, r *http.Request) {
	var req struct {
		wifi.Request
		Save bool `json:"save"`
		// Confirm has to be set to apply a plan that is marked as
		// dangerous.
		Confirm bool `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.makeWifi(r, req.Request)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.Dangerous && !req.Confirm {
		fail(w, http.StatusConflict, "this change can cut the tool off from a device and has to be confirmed")
		return
	}
	if !p.OK {
		fail(w, http.StatusConflict, "the plan has errors, nothing was applied")
		return
	}
	results := wifi.Apply(writing(r), p, s.dial, req.Save, s.distances())
	// The new interfaces are read at once, so the page that asked
	// shows them.
	s.ProbeAll(writing(r))
	reply(w, map[string]any{"plan": p, "results": results})
}
