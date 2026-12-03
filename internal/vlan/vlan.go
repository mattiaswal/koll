// Package vlan turns "this VLAN between these two ports" into config on
// every switch along the way.
package vlan

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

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
	// Shortest puts the VLAN on the shortest path only. Without it,
	// every link that traffic between the ends could take gets it, so
	// the VLAN keeps working when spanning tree forwards another way
	// or a link is lost.
	Shortest bool `json:"shortest,omitempty"`
}

// Hop is what one switch on the path has to do.
type Hop struct {
	Node     string   `json:"node"`
	Untagged []string `json:"untagged"`
	Tagged   []string `json:"tagged"`
	// Loop is set when the VLAN has more than one way between its
	// switches. Then the links form a loop, and every switch on it
	// has to run spanning tree, or one broadcast frame goes around
	// forever and takes the network down.
	Loop bool `json:"loop,omitempty"`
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
	// FilterOn is set when the change turns VLAN filtering on, on a
	// bridge that is in use without it. What then goes through the
	// bridge untagged stops, an address on the bridge itself included.
	FilterOn bool `json:"filterOn,omitempty"`
	// Dangerous is set when that bridge has the address the tool
	// reaches the switch on, so the change cuts the tool off from it.
	// Such a plan is only applied when that is confirmed.
	Dangerous bool `json:"dangerous,omitempty"`

	path  string
	patch json.RawMessage
}

type Plan struct {
	VID     int             `json:"vid"`
	Links   []topology.Link `json:"links"`
	Devices []*DevicePlan   `json:"devices"`
	// Warnings is about the plan as a whole, such as a redundant link
	// that could not be included.
	Warnings []string `json:"warnings,omitempty"`
	OK       bool     `json:"ok"`
	// Dangerous is set when the plan of any switch is.
	Dangerous bool `json:"dangerous,omitempty"`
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

// Route says which links carry the VLAN and which ports each switch
// needs in it.
//
// The shortest path between the two ends, over links where both
// switches are managed, is always part of it. Unless only the shortest
// path is asked for, so is every other link that traffic between the
// ends could take: the other way around a ring, and a second link
// between two switches. Which of the redundant links forwards is up to
// spanning tree, and it changes when a link is lost, so the VLAN has to
// be on all of them.
//
// The warnings are about redundant links that could not be included.
func Route(g *topology.Graph, req Request) (hops []Hop, links []topology.Link, warnings []string, err error) {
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
			return nil, nil, nil, fmt.Errorf("%s is not a managed device that could be read", label(e.Node))
		}
		if !hasPort(n.Info, e.Port) {
			return nil, nil, nil, fmt.Errorf("%s has no port %q", n.Label, e.Port)
		}
	}
	if req.A == req.B {
		return nil, nil, nil, fmt.Errorf("the two ends are the same port")
	}

	usable := func(id string) bool {
		n := nodes[id]
		return n != nil && n.Managed && n.Info != nil
	}
	// The links a VLAN can go over. A cable can carry it, and so can
	// a mesh link, where the radio is a port of the bridge like any
	// other. A station on an access point cannot: it only carries its
	// own traffic, and is no bridge port.
	var wired, radio []*topology.Link
	for i := range g.Links {
		l := &g.Links[i]
		if l.A.Node == l.B.Node || !usable(l.A.Node) || !usable(l.B.Node) {
			continue
		}
		if l.Wifi != nil && l.Wifi.Kind != "mesh" {
			radio = append(radio, l)
		} else {
			wired = append(wired, l)
		}
	}
	everything := slices.Concat(wired, radio)
	unfit := func(l *topology.Link) string {
		return fmt.Sprintf("the radio link between %s and %s. A station on an access point cannot carry a VLAN", label(l.A.Node), label(l.B.Node))
	}

	// Breadth first from A. via[n] is the link that reached n, and
	// order is the switches as they were reached, nearest first.
	via := map[string]*topology.Link{}
	seen := map[string]bool{req.A.Node: true}
	order := []string{req.A.Node}
	for at := 0; at < len(order); at++ {
		cur := order[at]
		for _, l := range wired {
			next := ""
			switch cur {
			case l.A.Node:
				next = l.B.Node
			case l.B.Node:
				next = l.A.Node
			}
			if next == "" || seen[next] {
				continue
			}
			seen[next] = true
			via[next] = l
			order = append(order, next)
		}
	}
	if !seen[req.B.Node] {
		for _, l := range radio {
			if between(everything, l, req.A.Node, req.B.Node) {
				return nil, nil, nil, fmt.Errorf("no path from %s to %s that can carry a VLAN: the way goes over %s",
					label(req.A.Node), label(req.B.Node), unfit(l))
			}
		}
		return nil, nil, nil, fmt.Errorf("no path from %s to %s through managed devices", label(req.A.Node), label(req.B.Node))
	}

	included := map[*topology.Link]bool{}
	for at := req.B.Node; at != req.A.Node; {
		l := via[at]
		if l.A.Port == "" || l.B.Port == "" {
			return nil, nil, nil, fmt.Errorf("the link between %s and %s has an unknown port", label(l.A.Node), label(l.B.Node))
		}
		included[l] = true
		if l.A.Node == at {
			at = l.B.Node
		} else {
			at = l.A.Node
		}
	}
	if !req.Shortest && req.A.Node != req.B.Node {
		for _, l := range wired {
			if included[l] || !between(wired, l, req.A.Node, req.B.Node) {
				continue
			}
			if l.A.Port == "" || l.B.Port == "" {
				warnings = append(warnings, fmt.Sprintf(
					"The link between %s and %s is another way between the ends, but one of its ports is not known, so the VLAN is not put on it.",
					label(l.A.Node), label(l.B.Node)))
				continue
			}
			included[l] = true
		}
		// A way that is left out is said, or it looks as if the
		// VLAN has the redundancy the map shows.
		for _, l := range radio {
			if between(everything, l, req.A.Node, req.B.Node) {
				warnings = append(warnings, fmt.Sprintf(
					"There is another way between the ends, over %s, so the VLAN is not put on that way.", unfit(l)))
			}
		}
	}

	// The switches in the order they are reached from A, each with its
	// ports on the included links.
	tagged := map[string][]string{}
	for _, l := range wired {
		if included[l] {
			links = append(links, *l)
			// One mesh radio is the port of the links to all its
			// peers.
			for _, e := range []topology.End{l.A, l.B} {
				if !slices.Contains(tagged[e.Node], e.Port) {
					tagged[e.Node] = append(tagged[e.Node], e.Port)
				}
			}
		}
	}
	for _, id := range order {
		if id != req.A.Node && id != req.B.Node && len(tagged[id]) == 0 {
			continue
		}
		h := Hop{Node: id, Untagged: []string{}, Tagged: tagged[id]}
		if h.Tagged == nil {
			h.Tagged = []string{}
		}
		for _, e := range []topology.End{req.A, req.B} {
			// An end picked on a link that carries the VLAN is not
			// an access port. The VLAN just reaches that switch
			// tagged.
			if e.Node == id && !slices.Contains(h.Tagged, e.Port) {
				h.Untagged = append(h.Untagged, e.Port)
			}
		}
		hops = append(hops, h)
	}
	// A network of switches with no loop in it has exactly one link
	// fewer than it has switches. More links than that is a loop.
	if len(links) > len(hops)-1 {
		for i := range hops {
			hops[i].Loop = true
		}
	}
	return hops, links, warnings, nil
}

// between reports whether a link is on some way from a to b that visits
// no switch twice, which is what makes it a link traffic between them
// can take. That is so when its two ends can be joined to a and b, one
// each, by paths that share no switch. It is found as a flow of two
// through the network, where every switch lets one path through.
func between(wired []*topology.Link, link *topology.Link, a, b string) bool {
	// Every switch is split in an "in" and an "out" half joined by one
	// unit, which is what keeps two paths from sharing it.
	type arc struct {
		to  string
		cap int
		rev int // index of the opposite arc in graph[to]
	}
	graph := map[string][]*arc{}
	add := func(from, to string) {
		graph[from] = append(graph[from], &arc{to, 1, len(graph[to])})
		graph[to] = append(graph[to], &arc{from, 0, len(graph[from]) - 1})
	}
	split := map[string]bool{}
	node := func(id string) {
		if !split[id] {
			split[id] = true
			add("in "+id, "out "+id)
		}
	}
	for _, l := range wired {
		node(l.A.Node)
		node(l.B.Node)
		add("out "+l.A.Node, "in "+l.B.Node)
		add("out "+l.B.Node, "in "+l.A.Node)
	}
	add("source", "in "+link.A.Node)
	add("source", "in "+link.B.Node)
	add("out "+a, "sink")
	add("out "+b, "sink")

	flow := 0
	for flow < 2 {
		// One more path from source to sink, breadth first.
		type step struct {
			from string
			arc  *arc
		}
		came := map[string]step{"source": {}}
		queue := []string{"source"}
		for len(queue) > 0 && came["sink"].arc == nil {
			at := queue[0]
			queue = queue[1:]
			for _, e := range graph[at] {
				if _, ok := came[e.to]; ok || e.cap == 0 {
					continue
				}
				came[e.to] = step{at, e}
				queue = append(queue, e.to)
			}
		}
		if came["sink"].arc == nil {
			return false
		}
		for at := "sink"; at != "source"; {
			st := came[at]
			st.arc.cap--
			graph[at][st.arc.rev].cap++
			at = st.from
		}
		flow++
	}
	return true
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
	hops, links, warnings, err := Route(g, req)
	if err != nil {
		return nil, err
	}
	p := &Plan{VID: req.VID, Links: links, Warnings: warnings, OK: true}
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
			if err == nil {
				err = verifyInfix(ctx, c, dp, p.VID)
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
