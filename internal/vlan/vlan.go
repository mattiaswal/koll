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
	return route(g, req, false)
}

// RouteNew is Route for an end B whose port is made by the same change
// as the VLAN, such as the interface of a new access point, so it is
// not on the device yet. The shortest path is found from A, so routes
// from one A to several ends share their way and never make a loop.
func RouteNew(g *topology.Graph, req Request) (hops []Hop, links []topology.Link, warnings []string, err error) {
	return route(g, req, true)
}

func route(g *topology.Graph, req Request, fresh bool) (hops []Hop, links []topology.Link, warnings []string, err error) {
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
		if !(fresh && e == req.B) && !hasPort(n.Info, e.Port) {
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
	if Looped(links) {
		for i := range hops {
			hops[i].Loop = true
		}
	}
	return hops, links, warnings, nil
}

// Looped reports whether the links make a loop that a bridge sees.
//
// Cables do when there are more of them than it takes to hold the
// switches together. A mesh is another matter. A switch has one mesh
// port however many peers it has, and the mesh finds its own way
// between them, so three switches that all hear each other are no loop
// to their bridges. A mesh is counted as one place that each of its
// switches has one link to. It is a loop only together with something
// else, such as a cable between two of its switches.
func Looped(links []topology.Link) bool {
	// What is joined: switches, and each mesh as a thing of its own.
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		if parent[x] == "" {
			parent[x] = x
		}
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	// A mesh is known by the ports that are on it. Ports that are
	// peers are on the same one.
	port := func(e topology.End) string { return "port " + e.Node + " " + e.Port }
	for _, l := range links {
		if l.Wifi != nil && l.Wifi.Kind == "mesh" {
			parent[find(port(l.A))] = find(port(l.B))
		}
	}
	type edge struct{ a, b string }
	edges := map[edge]bool{}
	wires := 0
	for _, l := range links {
		if l.Wifi != nil && l.Wifi.Kind == "mesh" {
			for _, e := range []topology.End{l.A, l.B} {
				edges[edge{"node " + e.Node, "mesh " + find(port(e))}] = true
			}
		} else {
			wires++
			wire := fmt.Sprint("wire ", wires)
			edges[edge{"node " + l.A.Node, wire}] = true
			edges[edge{"node " + l.B.Node, wire}] = true
		}
	}
	// Each cable is a place too, with a link from each of its ends,
	// which keeps two cables between the same switches apart. With
	// no loop, joining what the links join never joins what is joined
	// already.
	group := map[string]string{}
	var top func(string) string
	top = func(x string) string {
		if group[x] == "" {
			group[x] = x
		}
		if group[x] != x {
			group[x] = top(group[x])
		}
		return group[x]
	}
	keys := make([]edge, 0, len(edges))
	for e := range edges {
		keys = append(keys, e)
	}
	for _, e := range keys {
		a, b := top(e.a), top(e.b)
		if a == b {
			return true
		}
		group[a] = b
	}
	return false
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
		planHop(ctx, g, dp, req.VID, dial, nil)
		if dp.Error != "" {
			p.OK = false
		}
		p.Devices = append(p.Devices, dp)
	}
	return p, nil
}

// PlanHop reads one switch and works out what it takes to put the
// ports of the hop in the VLAN. Nothing is written. fresh is the
// interfaces the caller makes in the same change, by name, with the
// type of each.
func PlanHop(ctx context.Context, g *topology.Graph, h Hop, vid int, dial Dial, fresh map[string]string) *DevicePlan {
	dp := &DevicePlan{Hop: h, Label: h.Node, Changes: []string{}}
	planHop(ctx, g, dp, vid, dial, fresh)
	return dp
}

func planHop(ctx context.Context, g *topology.Graph, dp *DevicePlan, vid int, dial Dial, fresh map[string]string) {
	driver := ""
	for _, n := range g.Nodes {
		if n.ID == dp.Node {
			dp.Label, driver = n.Label, n.Info.Driver
		}
	}
	switch driver {
	case device.DriverInfix:
		c, err := dial(dp.Node)
		if err == nil {
			err = planInfix(ctx, c, dp, vid, fresh)
		}
		if err != nil {
			dp.Error = err.Error()
		}
	default:
		dp.Error = fmt.Sprintf("no VLAN support for the %s driver yet", driver)
	}
}

// Edit is the interfaces the plan writes, as the list that goes in
// ietf-interfaces, for a caller that sends them along with a change of
// its own. It is nil when there is nothing to write.
func (dp *DevicePlan) Edit() []map[string]any {
	var doc struct {
		Interfaces struct {
			Interface []map[string]any `json:"interface"`
		} `json:"ietf-interfaces:interfaces"`
	}
	if dp.patch == nil || json.Unmarshal(dp.patch, &doc) != nil {
		return nil
	}
	return doc.Interfaces.Interface
}

// Write sends the plan of one switch and waits for it to show.
func (dp *DevicePlan) Write(ctx context.Context, c *restconf.Client, vid int) error {
	if dp.patch == nil {
		return nil
	}
	if err := c.Patch(ctx, dp.path, dp.patch); err != nil {
		return err
	}
	return verifyInfix(ctx, c, dp, vid)
}

// Verify checks that the ports of the plan are in the VLAN, for a
// caller that wrote Edit itself.
func (dp *DevicePlan) Verify(ctx context.Context, c *restconf.Client, vid int) error {
	return verifyInfix(ctx, c, dp, vid)
}

// FarFirst gives the numbers 0 to n-1 in the order to write to the
// devices in: the one furthest from this machine first. A change that
// cuts a device off then does not take the ones behind it along before
// they have had theirs. dist is how many links each device is away, and
// node names device i. A device that is not in dist is not known to be
// behind anything, and goes first. Devices that are as far away keep
// their order.
func FarFirst(dist map[string]int, n int, node func(i int) string) []int {
	const unknown = 1 << 30
	far := func(i int) int {
		if d, ok := dist[node(i)]; ok {
			return d
		}
		return unknown
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return far(b) - far(a) })
	return order
}

// Apply writes the plan to running config, one switch at a time, and
// stops at the first failure. Switches written before the failure keep
// their change. The switches are written to in the order of FarFirst,
// and the outcomes are given in the order of the plan. With save,
// running is copied to startup on each switch that was written.
func Apply(ctx context.Context, p *Plan, dial Dial, save bool, dist map[string]int) []Outcome {
	out := make([]Outcome, len(p.Devices))
	failed := !p.OK
	for _, i := range FarFirst(dist, len(p.Devices), func(i int) string { return p.Devices[i].Node }) {
		dp := p.Devices[i]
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
		out[i] = o
	}
	return out
}
