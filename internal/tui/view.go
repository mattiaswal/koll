package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/topology"
)

// topo is the topology as the server tells it, with what the screens
// ask of it.
type topo struct {
	server.Topology
}

// UnmarshalJSON sees to that there is always a graph to read, also
// before the server has answered.
func (t *topo) UnmarshalJSON(raw []byte) error {
	t.Topology = server.Topology{}
	err := json.Unmarshal(raw, &t.Topology)
	t.init()
	return err
}

func (t *topo) init() {
	if t.Graph == nil {
		t.Graph = &topology.Graph{}
	}
}

func (t *topo) node(id string) *topology.Node {
	for i := range t.Nodes {
		if t.Nodes[i].ID == id {
			return &t.Nodes[i]
		}
	}
	return nil
}

func (t *topo) label(id string) string {
	if n := t.node(id); n != nil {
		return n.Label
	}
	return id
}

func (t *topo) locked(id string) bool {
	for _, l := range t.Locked {
		if l == id {
			return true
		}
	}
	return false
}

// managed is the devices of the project, in the order they are shown.
func (t *topo) managed() []*topology.Node {
	var out []*topology.Node
	for i := range t.Nodes {
		if t.Nodes[i].Managed {
			out = append(out, &t.Nodes[i])
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Label < out[b].Label })
	return out
}

// The lists, one at a time on the screen.
const (
	tabDevices = iota
	tabLinks
	tabAlarms
	tabNets
	tabs
)

var tabNames = [tabs]string{"Devices", "Links", "Alarms", "Networks"}

// A colour says how bad a line is. The screen maps it to what the
// terminal has.
type colour int

const (
	plain colour = iota
	dim
	good
	warn
	bad
	head
)

// line is one row of a list. id is the device it is about, for the
// lists where Enter opens one.
type line struct {
	text   string
	colour colour
	id     string
	// In an open device: the port the row is about, and the address
	// when it is one of the address rows.
	port, addr string
	// removable is set for an address that is in the config of the
	// device, and so can be taken out of it.
	removable bool
}

// list is one of the lists: a heading and its rows, in columns.
type list struct {
	head string
	rows []line
}

// table lays rows out in columns as wide as their widest cell.
func table(heads []string, rows [][]string) (string, []string) {
	w := make([]int, len(heads))
	for i, h := range heads {
		w[i] = utf8.RuneCountInString(h)
	}
	for _, r := range rows {
		for i, c := range r {
			if i < len(w) && utf8.RuneCountInString(c) > w[i] {
				w[i] = utf8.RuneCountInString(c)
			}
		}
	}
	format := func(cells []string) string {
		var b strings.Builder
		for i, c := range cells {
			if i >= len(w) {
				break
			}
			b.WriteString(c)
			if i < len(cells)-1 {
				b.WriteString(strings.Repeat(" ", w[i]-utf8.RuneCountInString(c)+2))
			}
		}
		return strings.TrimRight(b.String(), " ")
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = format(r)
	}
	return format(heads), out
}

func severity(s string) colour {
	switch s {
	case "critical", "major":
		return bad
	case "minor", "warning":
		return warn
	}
	return dim
}

// build makes the list for a tab.
func build(t *topo, tab int) list {
	var heads []string
	var cells [][]string
	var rows []line
	switch tab {
	case tabDevices:
		heads = []string{"Device", "Address", "Model", "Software", "Config", "Alarms", ""}
		for _, n := range t.managed() {
			l := line{id: n.ID}
			c := []string{n.Label, n.Address, "", "", "", "", ""}
			switch {
			case t.locked(n.ID):
				c[6], l.colour = "not logged in", warn
			case n.Error != "":
				c[6], l.colour = n.Error, bad
			}
			if i := n.Info; i != nil {
				c[2] = i.Model
				if i.Software != nil {
					c[3] = i.Software.Version
				}
				c[4] = i.Config
				if i.Config == "unsaved" && l.colour == plain {
					l.colour = warn
				}
				if len(i.Alarms) > 0 {
					c[5] = fmt.Sprintf("%d, %s", len(i.Alarms), i.Alarms[0].Severity)
					if s := severity(i.Alarms[0].Severity); s == bad || l.colour == plain {
						l.colour = s
					}
				}
			}
			cells, rows = append(cells, c), append(rows, l)
		}
	case tabLinks:
		heads = []string{"From", "Port", "To", "Port", "Carries"}
		for _, k := range t.Links {
			l := line{}
			what := ""
			if k.Wifi != nil {
				what = "wifi " + k.Wifi.SSID
				for _, r := range []*device.Radio{k.Wifi.A, k.Wifi.B} {
					if r != nil && r.Signal != 0 {
						what += fmt.Sprintf(" %d dBm", r.Signal)
						break
					}
				}
			} else {
				var v []string
				for _, lv := range k.VLANs {
					s := fmt.Sprint(lv.VID)
					if lv.Mismatch {
						s += "!"
					}
					v = append(v, s)
				}
				if len(v) > 0 {
					what = "VLAN " + strings.Join(v, " ")
				}
			}
			if k.Mismatch {
				what, l.colour = what+"  (a VLAN does not get across)", warn
			}
			a, b := t.node(k.A.Node), t.node(k.B.Node)
			if a != nil && b != nil && (!a.Managed || !b.Managed) && l.colour == plain {
				l.colour = dim
			}
			cells = append(cells, []string{t.label(k.A.Node), k.A.Port, t.label(k.B.Node), k.B.Port, what})
			rows = append(rows, l)
		}
	case tabAlarms:
		heads = []string{"Severity", "Device", "Alarm", "Since"}
		type entry struct {
			n *topology.Node
			a device.Alarm
		}
		var all []entry
		for _, n := range t.managed() {
			if n.Info == nil {
				continue
			}
			for _, a := range n.Info.Alarms {
				all = append(all, entry{n, a})
			}
		}
		sort.SliceStable(all, func(i, j int) bool {
			return device.SeverityRank(all[i].a.Severity) > device.SeverityRank(all[j].a.Severity)
		})
		for _, e := range all {
			cells = append(cells, []string{e.a.Severity, e.n.Label, alarmText(e.a), e.a.Since})
			rows = append(rows, line{id: e.n.ID, colour: severity(e.a.Severity)})
		}
	case tabNets:
		heads = []string{"Network", "Devices"}
		for _, n := range t.Nets {
			var who []string
			seen := map[string]bool{}
			for _, m := range n.Members {
				if !seen[m.Node] {
					seen[m.Node] = true
					who = append(who, t.label(m.Node))
				}
			}
			cells = append(cells, []string{n.Prefix, strings.Join(who, ", ")})
			rows = append(rows, line{})
		}
	}
	h, text := table(heads, cells)
	for i := range rows {
		rows[i].text = text[i]
	}
	return list{head: h, rows: rows}
}

func alarmText(a device.Alarm) string {
	if a.Text != "" {
		return a.Text
	}
	return strings.TrimSpace(a.Type + " " + a.Resource)
}

// detail is all there is to say about one device, as lines to scroll.
func detail(t *topo, id string) []line {
	n := t.node(id)
	if n == nil {
		return []line{{text: "The device is no longer in the project.", colour: warn}}
	}
	var out []line
	add := func(c colour, format string, a ...any) {
		out = append(out, line{text: fmt.Sprintf(format, a...), colour: c})
	}
	section := func(name string) {
		add(plain, "")
		add(head, "%s", name)
	}
	block := func(heads []string, cells [][]string, colours []colour) int {
		h, text := table(heads, cells)
		add(dim, "%s", h)
		for i, s := range text {
			add(colours[i], "%s", s)
		}
		return len(out) - len(text)
	}

	add(head, "%s", n.Label)
	if t.locked(n.ID) {
		add(warn, "Not logged in. Press l to log in.")
	} else if n.Error != "" {
		add(bad, "%s", n.Error)
	}
	facts := [][]string{{"Address", n.Address}}
	i := n.Info
	if i != nil {
		for _, f := range [][]string{{"Model", strings.TrimSpace(i.Vendor + " " + i.Model)}, {"Serial", i.Serial}, {"MAC", i.ChassisMAC}} {
			if f[1] != "" {
				facts = append(facts, f)
			}
		}
		if i.Software != nil && i.Software.Version != "" {
			facts = append(facts, []string{"Software", i.Software.Version})
		}
		if i.Config != "" {
			facts = append(facts, []string{"Config", map[string]string{"saved": "saved to startup", "unsaved": "not saved to startup, press s to save"}[i.Config]})
		}
	}
	followed := "read when asked, press r"
	for _, f := range t.Followed {
		if f == n.ID {
			followed = "shown as they happen"
		}
	}
	facts = append(facts, []string{"Changes", followed})
	_, text := table([]string{"", ""}, facts)
	for _, s := range text {
		add(plain, "%s", s)
	}
	if i == nil {
		return out
	}

	if len(i.Alarms) > 0 {
		section(fmt.Sprintf("Alarms (%d)", len(i.Alarms)))
		var cells [][]string
		var colours []colour
		for _, a := range i.Alarms {
			cells = append(cells, []string{a.Severity, alarmText(a), a.Since})
			colours = append(colours, severity(a.Severity))
		}
		block([]string{"Severity", "Alarm", "Since"}, cells, colours)
	}

	// Loopback and link-local addresses say nothing, and cannot be
	// changed from here.
	var cells [][]string
	var colours []colour
	var rows []line
	for _, p := range i.Interfaces {
		for _, a := range p.Addresses {
			if p.Type == "loopback" || strings.HasPrefix(a, "fe80:") {
				continue
			}
			set := false
			for _, c := range p.Configured {
				set = set || c == a
			}
			from := "from the device itself or DHCP"
			if set {
				from = "set in config"
			}
			cells, colours = append(cells, []string{p.Name, a, from}), append(colours, plain)
			rows = append(rows, line{port: p.Name, addr: a, removable: set})
		}
	}
	if len(cells) > 0 {
		section("IP addresses")
		at := block([]string{"Port", "Address", ""}, cells, colours)
		for n, r := range rows {
			out[at+n].port, out[at+n].addr, out[at+n].removable = r.port, r.addr, r.removable
		}
	}

	// Who is at the other end of each port, from the links.
	peer := map[string]string{}
	for _, k := range t.Links {
		if k.A.Node == n.ID {
			peer[k.A.Port] = strings.TrimSpace(t.label(k.B.Node) + " " + k.B.Port)
		}
		if k.B.Node == n.ID {
			peer[k.B.Port] = strings.TrimSpace(t.label(k.A.Node) + " " + k.A.Port)
		}
	}
	section("Ports")
	cells, colours = nil, nil
	for _, p := range i.Interfaces {
		link, c := "no link", dim
		switch {
		case p.AdminStatus == "down":
			link = "off"
		case p.OperStatus == "up":
			link, c = "up", plain
			if p.Speed > 0 {
				link = fmt.Sprintf("up %d Mbit/s", p.Speed)
			}
		}
		if p.Shelved {
			link += ", shelved"
		}
		var v []string
		for _, pv := range p.VLANs {
			s := fmt.Sprint(pv.VID)
			if pv.Tagged {
				s += "t"
			} else {
				s += "u"
			}
			v = append(v, s)
		}
		cells = append(cells, []string{p.Name, p.Type, link, p.Bridge, strings.Join(v, " "), peer[p.Name], strings.Join(p.Addresses, " ")})
		colours = append(colours, c)
	}
	at := block([]string{"Port", "Type", "Link", "Bridge", "VLANs", "Connected to", "Addresses"}, cells, colours)
	for n, p := range i.Interfaces {
		out[at+n].port = p.Name
	}
	return out
}

// summary is the one line that says how the network is.
func summary(t *topo) (string, colour) {
	devs := t.managed()
	unreachable, unsaved, alarmed := 0, 0, 0
	c := plain
	for _, n := range devs {
		if n.Error != "" && !t.locked(n.ID) {
			unreachable++
		}
		if n.Info == nil {
			continue
		}
		if n.Info.Config == "unsaved" {
			unsaved++
		}
		if len(n.Info.Alarms) > 0 {
			alarmed++
			if severity(n.Info.Alarms[0].Severity) == bad {
				c = bad
			}
		}
	}
	s := fmt.Sprintf("%d devices", len(devs))
	for _, p := range []struct {
		n    int
		what string
	}{{len(t.Locked), "not logged in"}, {unreachable, "unreachable"}, {unsaved, "with config not saved to startup"}, {alarmed, "with alarms"}} {
		if p.n > 0 {
			s += fmt.Sprintf(", %d %s", p.n, p.what)
			if c == plain {
				c = warn
			}
		}
	}
	return s, c
}

// fit cuts or pads s to exactly w columns.
func fit(s string, w int) string {
	s = clean(s)
	n := utf8.RuneCountInString(s)
	if n > w {
		r := []rune(s)
		if w > 1 {
			return string(r[:w-1]) + "…"
		}
		return string(r[:max(w, 0)])
	}
	return s + strings.Repeat(" ", w-n)
}

// clean takes the control characters out of a text. Names come from
// the network: a host name a phone asked DHCP with, an SSID, the text
// of an alarm. Written as they are, one with an escape sequence in it
// would be obeyed by the terminal.
func clean(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
