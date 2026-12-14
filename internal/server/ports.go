package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
)

// noLink reports whether an oper-status means there is no link. A
// switch port with nothing plugged in says lower-layer-down, a plain
// network card says down. Dormant, testing and unknown are left alone:
// the port is doing something, or nobody knows.
func noLink(operStatus string) bool {
	switch operStatus {
	case "down", "lower-layer-down", "not-present":
		return true
	}
	return false
}

// unusedPorts is the Ethernet ports of a device that are switched on
// and have a link-down alarm. A port whose alarm is shelved has none,
// which is how the user says that it is to stay on, so it is left
// alone. A device without the alarm model cannot say either, and there
// every port that is on without link counts. Bridges, VLAN interfaces,
// wifi and the loopback are not ports in this sense, and a port that
// is disabled already has nothing left to do.
func unusedPorts(info *device.Info) []string {
	out := []string{}
	if info == nil {
		return out
	}
	alarmed := map[string]bool{}
	for _, a := range info.Alarms {
		if a.Type == "link-down" {
			alarmed[a.Resource] = true
		}
	}
	for _, i := range info.Interfaces {
		if i.Type != "ethernet" || i.AdminStatus == "down" {
			continue
		}
		if info.HasAlarms && alarmed[i.Name] || !info.HasAlarms && noLink(i.OperStatus) {
			out = append(out, i.Name)
		}
	}
	return out
}

// PortList is the unused ports of one device.
type PortList struct {
	ID    string   `json:"id"`
	Label string   `json:"label"`
	Ports []string `json:"ports"`
}

// unused reads every device again and lists its unused ports. Nothing
// is changed.
func (s *Server) unused(ctx context.Context) []PortList {
	s.ProbeAll(ctx)
	out := []PortList{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.proj().Devices() {
		p := s.probes[d.ID]
		if p.info == nil {
			continue
		}
		label := labelOf(d, p.info)
		if ports := unusedPorts(p.info); len(ports) > 0 {
			out = append(out, PortList{ID: d.ID, Label: label, Ports: ports})
		}
	}
	return out
}

func (s *Server) listUnusedPorts(w http.ResponseWriter, r *http.Request) {
	reply(w, map[string]any{"devices": s.unused(r.Context())})
}

// PortResult is how switching ports off went on one device.
type PortResult struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Disabled []string `json:"disabled"`
	// Skipped is ports that were in the request but are no longer
	// unused, because something was plugged in since the list was made.
	Skipped []string `json:"skipped,omitempty"`
	Error   string   `json:"error,omitempty"`
	Saved   bool     `json:"saved,omitempty"`
	SaveErr string   `json:"saveError,omitempty"`
}

// disablePorts switches off the ports the user was shown. The devices
// are read again first, and only a port that is still unused is
// touched, so a link that came up in the meantime is left alone.
func (s *Server) disablePorts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ports map[string][]string `json:"ports"`
		Save  bool                `json:"save"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	now := s.unused(r.Context())
	results := []PortResult{}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for id, asked := range req.Ports {
		d, ok := s.proj().Device(id)
		if !ok || len(asked) == 0 {
			continue
		}
		res := PortResult{ID: id, Label: d.Address, Disabled: []string{}}
		var still []string
		for _, l := range now {
			if l.ID == id {
				res.Label, still = l.Label, l.Ports
			}
		}
		var ifs []map[string]any
		for _, p := range asked {
			if !slices.Contains(still, p) {
				res.Skipped = append(res.Skipped, p)
				continue
			}
			res.Disabled = append(res.Disabled, p)
			ifs = append(ifs, map[string]any{"name": p, "enabled": false})
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				mu.Lock()
				results = append(results, res)
				mu.Unlock()
			}()
			if len(ifs) == 0 {
				return
			}
			ctx, cancel := context.WithTimeout(writing(r), 30*time.Second)
			defer cancel()
			c := s.client(d)
			body := map[string]any{"ietf-interfaces:interfaces": map[string]any{"interface": ifs}}
			if err := c.Patch(ctx, "/data/ietf-interfaces:interfaces", body); err != nil {
				res.Error, res.Disabled = err.Error(), []string{}
				return
			}
			if req.Save {
				if err := c.CopyDatastore(ctx, "running", "startup"); err != nil {
					res.SaveErr = err.Error()
				} else {
					res.Saved = true
				}
			}
		}()
	}
	wg.Wait()
	slices.SortFunc(results, func(a, b PortResult) int {
		if a.Label < b.Label {
			return -1
		}
		if a.Label > b.Label {
			return 1
		}
		return 0
	})
	s.ProbeAll(writing(r))
	reply(w, map[string]any{"results": results})
}

// shelvePorts puts the link-down alarms of ports on one device aside,
// or takes them back. The ports stay switched on.
func (s *Server) shelvePorts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Node   string   `json:"node"`
		Ports  []string `json:"ports"`
		Shelve bool     `json:"shelve"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	d, ok := s.proj().Device(req.Node)
	if !ok {
		fail(w, http.StatusNotFound, "no device "+req.Node)
		return
	}
	s.mu.Lock()
	info := s.probes[d.ID].info
	s.mu.Unlock()
	if info == nil || !info.HasAlarms {
		fail(w, http.StatusBadRequest, "the device has no alarms to shelve")
		return
	}
	for _, p := range req.Ports {
		if !slices.ContainsFunc(info.Interfaces, func(i device.Interface) bool { return i.Name == p && i.Type == "ethernet" }) {
			fail(w, http.StatusBadRequest, "no port "+p+" on the device")
			return
		}
	}
	ctx, cancel := context.WithTimeout(writing(r), 30*time.Second)
	defer cancel()
	c := s.client(d)
	// From what the device has now. The shelf may have been changed
	// since it was read.
	shelf, err := device.ReadShelf(ctx, c)
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, p := range req.Ports {
		name := device.ShelfName(p)
		shelf = slices.DeleteFunc(shelf, func(have string) bool { return have == name })
		if req.Shelve {
			shelf = append(shelf, name)
		}
	}
	if err := device.WriteShelf(ctx, c, shelf); err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	s.probe(ctx, d)
	reply(w, s.topology())
}
