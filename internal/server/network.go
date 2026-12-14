package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/vlan"
)

// networkRequest puts the chosen switches on one IP network, on the
// VLAN they share. Each gets the next free address in it.
type networkRequest struct {
	VID    int      `json:"vid"`
	Prefix string   `json:"prefix"` // 10.10.0.0/24
	Nodes  []string `json:"nodes"`
	Save   bool     `json:"save"`
}

type networkPlan struct {
	Prefix  string         `json:"prefix"`
	Devices []*vlan.L3Plan `json:"devices"`
	OK      bool           `json:"ok"`
}

// planNetwork reads the switches and works out the interface and the
// address for each. Nothing is written.
func (s *Server) planNetwork(ctx context.Context, req networkRequest) (*networkPlan, error) {
	if req.VID < 1 || req.VID > 4094 {
		return nil, fmt.Errorf("VLAN ID must be 1 to 4094")
	}
	pfx, err := netip.ParsePrefix(strings.TrimSpace(req.Prefix))
	if err != nil {
		return nil, fmt.Errorf("%q is not a network with a prefix length, such as 10.10.0.0/24", req.Prefix)
	}
	network := pfx.Masked()
	if a := network.Addr(); a.IsMulticast() || a.IsLoopback() || a.IsUnspecified() || a.IsLinkLocalUnicast() {
		return nil, fmt.Errorf("%s cannot be used for this", network)
	}
	if len(req.Nodes) == 0 {
		return nil, fmt.Errorf("no switches are chosen")
	}

	// Every address that is known to be taken, anywhere.
	s.ProbeAll(ctx)
	s.mu.Lock()
	probes := map[string]probe{}
	for id, p := range s.probes {
		probes[id] = p
	}
	s.mu.Unlock()
	used := map[netip.Addr]bool{}
	for _, p := range probes {
		if p.info == nil {
			continue
		}
		for _, i := range p.info.Interfaces {
			for _, a := range i.Addresses {
				if o, err := netip.ParsePrefix(a); err == nil {
					used[o.Addr()] = true
				}
			}
		}
	}
	// Addresses are handed out from the bottom of the network. The
	// network and broadcast addresses of an IPv4 network are skipped,
	// and so is the all zeroes address of an IPv6 one.
	cursor := network.Addr()
	next := func() (netip.Addr, error) {
		for {
			if cursor = cursor.Next(); !cursor.IsValid() || !network.Contains(cursor) {
				return netip.Addr{}, fmt.Errorf("there are no free addresses left in %s", network)
			}
			if network.Addr().Is4() && network.Bits() < 31 && cursor == broadcast(network) {
				continue
			}
			if !used[cursor] {
				used[cursor] = true
				return cursor, nil
			}
		}
	}
	if network.Addr().Is4() && network.Bits() >= 31 {
		cursor = network.Addr().Prev() // a /31 uses both its addresses
	}

	out := &networkPlan{Prefix: network.String(), OK: true}
	for _, id := range req.Nodes {
		d, ok := s.proj().Device(id)
		if !ok {
			return nil, fmt.Errorf("no device %s", id)
		}
		p := &vlan.L3Plan{Node: id, Label: d.Address, Changes: []string{}}
		info := probes[id].info
		switch {
		case info == nil:
			p.Error = "the device cannot be read: " + probes[id].err
		case info.Driver != device.DriverInfix:
			p.Label = labelOf(d, info)
			p.Error = fmt.Sprintf("no support for the %s driver yet", info.Driver)
		default:
			p.Label = labelOf(d, info)
			if err := vlan.PlanL3(ctx, s.client(d), p, req.VID, network, next); err != nil {
				p.Error = err.Error()
			}
		}
		if p.Error != "" {
			out.OK = false
		}
		out.Devices = append(out.Devices, p)
	}
	return out, nil
}

func (s *Server) previewNetwork(w http.ResponseWriter, r *http.Request) {
	var req networkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.planNetwork(r.Context(), req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply(w, p)
}

type networkResult struct {
	Node    string `json:"node"`
	Label   string `json:"label"`
	Status  string `json:"status"` // applied, unchanged, failed or skipped
	Error   string `json:"error,omitempty"`
	Saved   bool   `json:"saved,omitempty"`
	SaveErr string `json:"saveError,omitempty"`
}

// applyNetwork plans again from what the switches have now, and writes
// it only if every switch can be done, so a network is not left half
// set up because of something the preview already showed.
func (s *Server) applyNetwork(w http.ResponseWriter, r *http.Request) {
	var req networkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := s.planNetwork(r.Context(), req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if !p.OK {
		fail(w, http.StatusConflict, "the plan has errors, nothing was applied")
		return
	}
	// It stops at the first switch that fails. What went wrong there
	// will most likely go wrong on the next one too, and a switch
	// that was not written to has nothing to be put right. The switch
	// furthest from this machine is written to first.
	results := make([]networkResult, len(p.Devices))
	stopped := false
	for _, i := range vlan.FarFirst(s.distances(), len(p.Devices), func(i int) string { return p.Devices[i].Node }) {
		dp := p.Devices[i]
		res := networkResult{Node: dp.Node, Label: dp.Label, Status: "unchanged"}
		if stopped {
			res.Status = "skipped"
			results[i] = res
			continue
		}
		if dp.Pending() {
			d, _ := s.proj().Device(dp.Node)
			ctx, cancel := context.WithTimeout(writing(r), 40*time.Second)
			c := s.client(d)
			err := dp.Write(ctx, c)
			if err == nil {
				err = dp.Verify(ctx, c)
			}
			if err != nil {
				res.Status, res.Error = "failed", err.Error()
				stopped = true
			} else {
				res.Status = "applied"
				if req.Save {
					if err := c.CopyDatastore(ctx, "running", "startup"); err != nil {
						res.SaveErr = err.Error()
					} else {
						res.Saved = true
					}
				}
			}
			cancel()
		}
		results[i] = res
	}
	s.ProbeAll(writing(r))
	reply(w, map[string]any{"plan": p, "results": results})
}
