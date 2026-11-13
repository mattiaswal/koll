// Package vlan turns "this VLAN between these two ports" into config on
// every switch along the way.
package vlan

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/topology"
)

// Request asks for VLAN VID between two ports. An end becomes an
// untagged access port, unless it is the link towards the other end.
// The links between the ends carry the VLAN tagged.
type Request struct {
	A   topology.End `json:"a"`
	B   topology.End `json:"b"`
	VID int          `json:"vid"`
}

// Hop is what one switch on the path has to do.
type Hop struct {
	Node     string   `json:"node"`
	Untagged []string `json:"untagged"`
	Tagged   []string `json:"tagged"`
}

// DevicePlan is the change for one switch. Changes is for the user to
// read. Error is set when the switch cannot be configured, and then
// nothing may be applied anywhere.
type DevicePlan struct {
	Hop
	Label    string   `json:"label"`
	Bridge   string   `json:"bridge,omitempty"`
	Changes  []string `json:"changes"`
	Warnings []string `json:"warnings,omitempty"`
	Error    string   `json:"error,omitempty"`

	path  string
	patch json.RawMessage
}

type Plan struct {
	VID     int             `json:"vid"`
	Links   []topology.Link `json:"links"`
	Devices []*DevicePlan   `json:"devices"`
	OK      bool            `json:"ok"`
}

// Outcome is the result of applying the plan to one switch.
type Outcome struct {
	Node    string `json:"node"`
	Label   string `json:"label"`
	Status  string `json:"status"` // applied, unchanged, failed or skipped
	Error   string `json:"error,omitempty"`
	Saved   bool   `json:"saved,omitempty"`
	SaveErr string `json:"saveError,omitempty"`
}

// Dial returns a client for a managed node.
type Dial func(node string) (*restconf.Client, error)

// Route finds the shortest path between the two ends over links where
// both switches are managed, and says which ports each switch needs in
// the VLAN.
func Route(g *topology.Graph, req Request) ([]Hop, []topology.Link, error) {
	nodes := map[string]*topology.Node{}
	for i := range g.Nodes {
		nodes[g.Nodes[i].ID] = &g.Nodes[i]
	}
	label := func(id string) string {
		if n := nodes[id]; n != nil {
			return n.Label
		}
		return id
	}
	for _, e := range []topology.End{req.A, req.B} {
		n := nodes[e.Node]
		if n == nil || !n.Managed || n.Info == nil {
			return nil, nil, fmt.Errorf("%s is not a managed device that could be read", label(e.Node))
		}
		if !hasPort(n.Info, e.Port) {
			return nil, nil, fmt.Errorf("%s has no port %q", n.Label, e.Port)
		}
	}
	if req.A == req.B {
		return nil, nil, fmt.Errorf("the two ends are the same port")
	}

	usable := func(id string) bool {
		n := nodes[id]
		return n != nil && n.Managed && n.Info != nil
	}
	// Breadth first from A. via[n] is the link that reached n.
	via := map[string]*topology.Link{}
	seen := map[string]bool{req.A.Node: true}
	queue := []string{req.A.Node}
	for len(queue) > 0 && !seen[req.B.Node] {
		cur := queue[0]
		queue = queue[1:]
		for i := range g.Links {
			l := &g.Links[i]
			next := ""
			switch cur {
			case l.A.Node:
				next = l.B.Node
			case l.B.Node:
				next = l.A.Node
			}
			// A radio link is left out. A plain station cannot carry
			// tagged frames to its access point.
			if next == "" || seen[next] || !usable(next) || l.Wifi != nil {
				continue
			}
			seen[next] = true
			via[next] = l
			queue = append(queue, next)
		}
	}
	if !seen[req.B.Node] {
		return nil, nil, fmt.Errorf("no path from %s to %s through managed devices", label(req.A.Node), label(req.B.Node))
	}

	var links []topology.Link
	for at := req.B.Node; at != req.A.Node; {
		l := via[at]
		if l.A.Port == "" || l.B.Port == "" {
			return nil, nil, fmt.Errorf("the link between %s and %s has an unknown port", label(l.A.Node), label(l.B.Node))
		}
		links = append([]topology.Link{*l}, links...)
		if l.A.Node == at {
			at = l.B.Node
		} else {
			at = l.A.Node
		}
	}

	hops := []Hop{{Node: req.A.Node, Untagged: []string{req.A.Port}, Tagged: []string{}}}
	at := req.A.Node
	for _, l := range links {
		near, far := l.A, l.B
		if near.Node != at {
			near, far = far, near
		}
		last := &hops[len(hops)-1]
		last.Tagged = append(last.Tagged, near.Port)
		hops = append(hops, Hop{Node: far.Node, Untagged: []string{}, Tagged: []string{far.Port}})
		at = far.Node
	}
	last := &hops[len(hops)-1]
	last.Untagged = append(last.Untagged, req.B.Port)

	// An end picked on the link towards the other end is not an access
	// port. The VLAN just reaches that switch tagged.
	for i := range hops {
		h := &hops[i]
		keep := []string{}
		for _, u := range h.Untagged {
			trunk := false
			for _, t := range h.Tagged {
				trunk = trunk || u == t
			}
			if !trunk {
				keep = append(keep, u)
			}
		}
		h.Untagged = keep
	}
	return hops, links, nil
}

func hasPort(info *device.Info, name string) bool {
	for _, i := range info.Interfaces {
		if i.Name == name {
			return name != ""
		}
	}
	return false
}

// Make routes the request and reads each switch on the path to work out
// what has to change. Nothing is written.
func Make(ctx context.Context, g *topology.Graph, req Request, dial Dial) (*Plan, error) {
	if req.VID < 1 || req.VID > 4094 {
		return nil, fmt.Errorf("VLAN ID must be 1 to 4094")
	}
	hops, links, err := Route(g, req)
	if err != nil {
		return nil, err
	}
	p := &Plan{VID: req.VID, Links: links, OK: true}
	for _, h := range hops {
		dp := &DevicePlan{Hop: h, Label: h.Node, Changes: []string{}}
		for _, e := range []topology.End{req.A, req.B} {
			if e.Node != h.Node {
				continue
			}
			for _, t := range h.Tagged {
				if t == e.Port {
					dp.Warnings = append(dp.Warnings, fmt.Sprintf(
						"%s is the link towards the other end, so the VLAN stays tagged on it and no access port is set here.", t))
				}
			}
		}
		driver := ""
		for _, n := range g.Nodes {
			if n.ID == h.Node {
				dp.Label, driver = n.Label, n.Info.Driver
			}
		}
		switch driver {
		case device.DriverInfix:
			c, err := dial(h.Node)
			if err == nil {
				err = planInfix(ctx, c, dp, req.VID)
			}
			if err != nil {
				dp.Error = err.Error()
			}
		default:
			dp.Error = fmt.Sprintf("no VLAN support for the %s driver yet", driver)
		}
		if dp.Error != "" {
			p.OK = false
		}
		p.Devices = append(p.Devices, dp)
	}
	return p, nil
}

// Apply writes the plan to running config, one switch at a time, and
// stops at the first failure. Switches written before the failure keep
// their change. With save, running is copied to startup on each switch
// that was written.
func Apply(ctx context.Context, p *Plan, dial Dial, save bool) []Outcome {
	var out []Outcome
	failed := !p.OK
	for _, dp := range p.Devices {
		o := Outcome{Node: dp.Node, Label: dp.Label}
		switch {
		case failed:
			o.Status = "skipped"
		case dp.patch == nil:
			o.Status = "unchanged"
		default:
			c, err := dial(dp.Node)
			if err == nil {
				err = c.Patch(ctx, dp.path, dp.patch)
			}
			if err != nil {
				o.Status, o.Error = "failed", err.Error()
				failed = true
				break
			}
			o.Status = "applied"
			if save {
				if err := c.CopyDatastore(ctx, "running", "startup"); err != nil {
					o.SaveErr = err.Error()
				} else {
					o.Saved = true
				}
			}
		}
		out = append(out, o)
	}
	return out
}
