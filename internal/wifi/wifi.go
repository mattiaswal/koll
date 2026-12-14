// Package wifi turns "this SSID on these access points" into config on
// each of them, and on the switches its VLAN has to pass.
package wifi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/topology"
	"github.com/mattiaswal/koll/internal/vlan"
)

// Bands is the bands an SSID can be on, lowest first, as Infix names
// them.
var Bands = []string{"2.4GHz", "5GHz", "6GHz"}

var modes = []string{"auto", "open", "wpa2-personal", "wpa3-personal", "wpa2-wpa3-personal"}

// Request asks for an SSID on the radios of Nodes that are on one of
// Bands. An SSID that is there already is changed to what is asked.
type Request struct {
	SSID  string   `json:"ssid"`
	Nodes []string `json:"nodes"`
	Bands []string `json:"bands"`
	// Names is the interface to make for each band, by band. A band
	// without a name, and a device where the name is taken, get the
	// next free wifiN.
	Names map[string]string `json:"names,omitempty"`
	// Passphrase may be left out when the device has the SSID
	// already, and then the one in use is kept.
	Passphrase string `json:"passphrase,omitempty"`
	// Security is the mode. Empty keeps what the SSID has on the
	// device, and is auto for a new one.
	Security string `json:"security,omitempty"`
	// Roaming turns on 802.11k, r and v, so that clients move between
	// the access points without logging in again.
	Roaming bool `json:"roaming"`
	// Steering makes the 2.4 GHz access point of a device send clients
	// to the same SSID on a higher band of that device.
	Steering bool `json:"steering"`
	// VID is the VLAN the clients land in. Zero puts the access point
	// in the bridge as it is.
	VID int `json:"vid,omitempty"`
	// VIDs is another VLAN than VID, for the devices that have one.
	VIDs map[string]int `json:"vids,omitempty"`
	// Uplink is a port the VLAN is taken to, from every access point.
	Uplink *topology.End `json:"uplink,omitempty"`
	// UplinkTagged leaves the VLAN tagged on the uplink port, as
	// towards a router that has several VLANs on the one port.
	// Without it the uplink is an access port in the VLAN.
	UplinkTagged bool `json:"uplinkTagged,omitempty"`
	// Redundant puts the VLAN on every link that traffic between an
	// access point and the uplink could take, and not only on the
	// shortest way. That makes a loop of the VLAN where the network
	// has one, and then spanning tree is turned on.
	Redundant bool `json:"redundant,omitempty"`
}

func (r *Request) vid(node string) int {
	if v, ok := r.VIDs[node]; ok {
		return v
	}
	return r.VID
}

// Interface is one access point of the SSID, on one radio.
type Interface struct {
	Name  string `json:"name"`
	Radio string `json:"radio"`
	Band  string `json:"band"`
	// New is set for one the plan makes.
	New bool `json:"new,omitempty"`
}

// DevicePlan is the change for one device. Error is set when it cannot
// be done, and then nothing may be applied anywhere.
type DevicePlan struct {
	Node  string `json:"node"`
	Label string `json:"label"`
	// AP is set for a device that sends the SSID. The others only
	// carry its VLAN.
	AP         bool        `json:"ap"`
	Interfaces []Interface `json:"interfaces,omitempty"`
	VID        int         `json:"vid,omitempty"`
	Bridge     string      `json:"bridge,omitempty"`
	Changes    []string    `json:"changes"`
	Warnings   []string    `json:"warnings,omitempty"`
	Error      string      `json:"error,omitempty"`
	// FilterOn and Dangerous are as in a VLAN plan.
	FilterOn  bool `json:"filterOn,omitempty"`
	Dangerous bool `json:"dangerous,omitempty"`

	ssid string
	// edit is what is merged into running on an access point.
	edit map[string]any
	// hop is the VLAN part. A switch that only carries the VLAN has
	// nothing else.
	hop *vlan.DevicePlan
	// fresh is the interfaces that are made, with their type.
	fresh map[string]string
	wifi  []map[string]any
	// cfg is the running config the plan was made from.
	cfg *running
}

type Plan struct {
	SSID    string          `json:"ssid"`
	Devices []*DevicePlan   `json:"devices"`
	Links   []topology.Link `json:"links,omitempty"`
	// Warnings is about the plan as a whole.
	Warnings  []string `json:"warnings,omitempty"`
	OK        bool     `json:"ok"`
	Dangerous bool     `json:"dangerous,omitempty"`
}

type apConfig struct {
	SSID     string `json:"ssid"`
	Security struct {
		Mode   string `json:"mode"`
		Secret string `json:"secret"`
	} `json:"security"`
	Roaming struct {
		K *struct{} `json:"dot11k"`
		R *struct {
			Domain string `json:"mobility-domain"`
		} `json:"dot11r"`
		V *struct {
			Steering *bool `json:"band-steering"`
		} `json:"dot11v"`
	} `json:"roaming"`
}

type cfgIf struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Wifi *struct {
		Radio   string          `json:"radio"`
		AP      *apConfig       `json:"access-point"`
		Station json.RawMessage `json:"station"`
		Mesh    json.RawMessage `json:"mesh-point"`
	} `json:"infix-interfaces:wifi"`
	Port *struct {
		Bridge string `json:"bridge"`
	} `json:"infix-interfaces:bridge-port"`
	Bridge *struct {
		VLANs *struct {
			VLAN []struct {
				VID      int      `json:"vid"`
				Untagged []string `json:"untagged"`
				Tagged   []string `json:"tagged"`
			} `json:"vlan"`
		} `json:"vlans"`
	} `json:"infix-interfaces:bridge"`
	VLAN *struct {
		ID    int    `json:"id"`
		Lower string `json:"lower-layer-if"`
	} `json:"infix-interfaces:vlan"`
	IPv4 struct {
		Address []json.RawMessage `json:"address"`
	} `json:"ietf-ip:ipv4"`
	IPv6 struct {
		Address []json.RawMessage `json:"address"`
	} `json:"ietf-ip:ipv6"`
}

func (i *cfgIf) ap() *apConfig {
	if i.Wifi == nil {
		return nil
	}
	return i.Wifi.AP
}

func (i *cfgIf) isBridge() bool {
	return i.Type == "bridge" || strings.HasSuffix(i.Type, ":bridge")
}

// running is what is read of the running config of an access point.
type running struct {
	Interfaces struct {
		Interface []*cfgIf `json:"interface"`
	} `json:"ietf-interfaces:interfaces"`
	Hardware struct {
		Wifi struct {
			Country string `json:"country-code"`
		} `json:"infix-hardware:wifi"`
		Component []struct {
			Name  string `json:"name"`
			Class string `json:"class"`
			Radio *struct {
				Band string `json:"band"`
			} `json:"infix-hardware:wifi-radio"`
		} `json:"component"`
	} `json:"ietf-hardware:hardware"`
	Keystore struct {
		Keys struct {
			Key []struct {
				Name  string `json:"name"`
				Clear string `json:"cleartext-symmetric-key"`
			} `json:"symmetric-key"`
		} `json:"symmetric-keys"`
	} `json:"ietf-keystore:keystore"`
}

var (
	ifName   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,14}$`)
	keyChars = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
)

func check(req *Request) error {
	req.SSID = strings.TrimSpace(req.SSID)
	if req.SSID == "" || len(req.SSID) > 32 {
		return fmt.Errorf("an SSID is 1 to 32 characters")
	}
	if len(req.Nodes) == 0 {
		return fmt.Errorf("no access points are chosen")
	}
	if len(req.Bands) == 0 {
		return fmt.Errorf("no band is chosen")
	}
	for _, b := range req.Bands {
		if !slices.Contains(Bands, b) {
			return fmt.Errorf("%q is not a band. The bands are %s", b, strings.Join(Bands, ", "))
		}
	}
	used := map[string]string{}
	for band, name := range req.Names {
		if !slices.Contains(req.Bands, band) || name == "" {
			delete(req.Names, band)
			continue
		}
		if !ifName.MatchString(name) {
			return fmt.Errorf("%q cannot be the name of an interface", name)
		}
		if other, ok := used[name]; ok {
			return fmt.Errorf("%s and %s cannot both have the interface %s, each band is an interface of its own", min(band, other), max(band, other), name)
		}
		used[name] = band
	}
	if req.Security != "" && !slices.Contains(modes, req.Security) {
		return fmt.Errorf("%q is not a security mode", req.Security)
	}
	if p := req.Passphrase; p != "" {
		if len(p) < 8 || len(p) > 63 {
			return fmt.Errorf("a passphrase is 8 to 63 characters")
		}
		for _, r := range p {
			if r < 0x20 || r > 0x7e {
				return fmt.Errorf("a passphrase can only have plain ASCII characters in it")
			}
		}
	}
	for _, node := range req.Nodes {
		v := req.vid(node)
		if v < 0 || v > 4094 {
			return fmt.Errorf("VLAN ID must be 1 to 4094")
		}
		if v == 0 && req.Uplink != nil {
			return fmt.Errorf("an uplink is where the VLAN is taken, so it needs a VLAN")
		}
	}
	return nil
}

// Make reads each access point and works out what has to change, there
// and on the switches the VLAN goes through. Nothing is written.
func Make(ctx context.Context, g *topology.Graph, req Request, dial vlan.Dial) (*Plan, error) {
	if err := check(&req); err != nil {
		return nil, err
	}
	p := &Plan{SSID: req.SSID, OK: true}
	seen := map[string]bool{}
	for _, id := range req.Nodes {
		if seen[id] {
			continue
		}
		seen[id] = true
		dp := &DevicePlan{Node: id, Label: id, AP: true, VID: req.vid(id), Changes: []string{}, ssid: req.SSID}
		if err := planAP(ctx, g, &req, dp, dial); err != nil {
			dp.Error = err.Error()
		}
		p.Devices = append(p.Devices, dp)
	}
	aps := slices.Clone(p.Devices)

	// The VLANs, one at a time. Most often there is one for them all.
	var vids []int
	for _, dp := range aps {
		if dp.VID != 0 && !slices.Contains(vids, dp.VID) {
			vids = append(vids, dp.VID)
		}
	}
	sort.Ints(vids)
	for _, vid := range vids {
		p.route(ctx, g, &req, aps, vid, dial)
	}

	working := 0
	for _, dp := range aps {
		if dp.Error == "" {
			dp.finish()
			working++
		}
	}
	if req.Roaming && working > 1 {
		if len(vids) > 1 || (len(vids) == 1 && slices.ContainsFunc(aps, func(dp *DevicePlan) bool { return dp.VID == 0 })) {
			p.Warnings = append(p.Warnings,
				"The access points put the clients in different VLANs. A client that roams between two of them keeps its address, which is then in the wrong network.")
		}
		for _, dp := range aps {
			dp.keyPath()
		}
	}
	for _, dp := range p.Devices {
		if dp.Error != "" {
			p.OK = false
		}
	}
	return p, nil
}

// planAP reads one access point and works out the wifi side of it: the
// radios, the interfaces and the passphrase. The VLAN comes after.
func planAP(ctx context.Context, g *topology.Graph, req *Request, dp *DevicePlan, dial vlan.Dial) error {
	var node *topology.Node
	for i := range g.Nodes {
		if g.Nodes[i].ID == dp.Node {
			node = &g.Nodes[i]
		}
	}
	if node == nil || !node.Managed || node.Info == nil {
		return fmt.Errorf("not a managed device that could be read")
	}
	dp.Label = node.Label
	if node.Info.Driver != device.DriverInfix {
		return fmt.Errorf("no wifi support for the %s driver yet", node.Info.Driver)
	}
	c, err := dial(dp.Node)
	if err != nil {
		return err
	}
	cfg := &running{}
	// The interfaces, the radios and the keystore are all needed, so
	// the whole of running is read in one go.
	raw, err := c.Datastore(ctx, "running")
	if err == nil {
		err = json.Unmarshal(raw, cfg)
	}
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	dp.cfg = cfg

	// The radios, from config and from what the hardware says. A
	// radio nobody has set up is only in the latter.
	type radio struct {
		name  string
		band  string
		bands []string
		ifs   []*cfgIf
		set   bool // the plan sets its band
	}
	var radios []*radio
	find := func(name string) *radio {
		for _, r := range radios {
			if r.name == name {
				return r
			}
		}
		r := &radio{name: name}
		radios = append(radios, r)
		return r
	}
	for _, comp := range cfg.Hardware.Component {
		if strings.HasSuffix(comp.Class, ":wifi") {
			r := find(comp.Name)
			if comp.Radio != nil {
				r.band = comp.Radio.Band
			}
		}
	}
	for _, o := range node.Info.Radios {
		r := find(o.Name)
		r.bands = o.Bands
		if r.band == "" {
			r.band = o.Band
		}
	}
	if len(radios) == 0 {
		return fmt.Errorf("has no wifi radio")
	}
	sort.Slice(radios, func(a, b int) bool { return radios[a].name < radios[b].name })
	taken := map[string]bool{}
	for _, i := range cfg.Interfaces.Interface {
		taken[i.Name] = true
		if i.Wifi != nil && i.Wifi.Radio != "" {
			r := find(i.Wifi.Radio)
			r.ifs = append(r.ifs, i)
		}
	}
	has := func(r *radio) *cfgIf {
		for _, i := range r.ifs {
			if ap := i.ap(); ap != nil && ap.SSID == req.SSID {
				return i
			}
		}
		return nil
	}

	// One radio for each band that is asked for.
	chosen := map[string]*radio{}
	var missing []string
	for _, band := range Bands {
		if !slices.Contains(req.Bands, band) {
			continue
		}
		var pick *radio
		for _, r := range radios {
			if r.band == band && (pick == nil || (has(pick) == nil && has(r) != nil)) {
				pick = r
			}
		}
		// A radio that is not in use yet can be set to the band.
		for _, r := range radios {
			if pick == nil && r.band == "" && len(r.ifs) == 0 && slices.Contains(r.bands, band) {
				pick, r.band, r.set = r, band, true
			}
		}
		// A radio with a station or a mesh point on it has no band of
		// its own, it follows the other end. It is the reason there
		// is no radio, so it is what is said.
		for _, r := range radios {
			if pick != nil || r.band == band || (len(r.bands) > 0 && !slices.Contains(r.bands, band)) {
				continue
			}
			for _, i := range r.ifs {
				if i.Wifi.Station != nil || i.Wifi.Mesh != nil {
					pick = r
				}
			}
		}
		if pick == nil {
			missing = append(missing, band)
			continue
		}
		chosen[band] = pick
	}
	if len(chosen) == 0 {
		return fmt.Errorf("has no radio for %s", strings.Join(missing, " or "))
	}
	if len(missing) > 0 {
		dp.Warnings = append(dp.Warnings, fmt.Sprintf("There is no radio for %s here, so the SSID is not put on that band.", strings.Join(missing, " or ")))
	}
	if cc := cfg.Hardware.Wifi.Country; cc == "" || cc == "00" {
		return fmt.Errorf("the country code for wifi is not set. Set it on the device first, the channels a radio may use depend on it")
	}

	// Every access point of the SSID on the device: the ones on the
	// chosen radios, made if they are not there, and the ones it has
	// on other radios already. They are kept alike.
	type member struct {
		Interface
		cur *apConfig
	}
	var members []*member
	// The names that are asked for are kept for their bands.
	held := map[string]bool{}
	for _, name := range req.Names {
		held[name] = true
	}
	next := func(band string) string {
		if n := req.Names[band]; n != "" && !taken[n] {
			return n
		}
		for n := 0; ; n++ {
			if name := fmt.Sprintf("wifi%d", n); !taken[name] && !held[name] {
				return name
			}
		}
	}
	for _, band := range Bands {
		r := chosen[band]
		if r == nil {
			continue
		}
		for _, i := range r.ifs {
			if i.Wifi.Station != nil || i.Wifi.Mesh != nil {
				what := "a station"
				if i.Wifi.Mesh != nil {
					what = "a mesh point"
				}
				return fmt.Errorf("%s is %s on %s, and a radio cannot have that and an access point", i.Name, what, r.name)
			}
		}
		if i := has(r); i != nil {
			members = append(members, &member{Interface{Name: i.Name, Radio: r.name, Band: band}, i.ap()})
			continue
		}
		name := next(band)
		if want := req.Names[band]; want != "" && name != want {
			dp.Warnings = append(dp.Warnings, fmt.Sprintf("There is an interface %s here already, so %s is used for %s.", want, name, band))
		}
		taken[name] = true
		if r.set {
			dp.Changes = append(dp.Changes, fmt.Sprintf("set %s to %s", r.name, band))
		}
		if len(r.ifs) > 0 {
			var names []string
			for _, i := range r.ifs {
				names = append(names, i.Name)
			}
			dp.Warnings = append(dp.Warnings, fmt.Sprintf(
				"%s has %s on it already. One more interface makes the radio start again, so the clients there lose contact for a moment.",
				r.name, strings.Join(names, " and ")))
		}
		members = append(members, &member{Interface{Name: name, Radio: r.name, Band: band, New: true}, nil})
	}
	for _, r := range radios {
		if i := has(r); i != nil && !slices.ContainsFunc(members, func(m *member) bool { return m.Name == i.Name }) && r.band != "" {
			members = append(members, &member{Interface{Name: i.Name, Radio: r.name, Band: r.band}, i.ap()})
		}
	}

	sort.SliceStable(members, func(a, b int) bool {
		return slices.Index(Bands, members[a].Band) < slices.Index(Bands, members[b].Band)
	})

	// The security mode and the passphrase. An SSID that is on the
	// device already keeps what it has, unless something else is
	// asked for.
	mode, secret := req.Security, ""
	for _, m := range members {
		if m.cur == nil {
			continue
		}
		if mode == "" {
			mode = m.cur.Security.Mode
		}
		if secret == "" {
			secret = m.cur.Security.Secret
		}
	}
	if mode == "" {
		mode = "auto"
	}
	body := map[string]any{}
	if mode == "open" {
		secret = ""
		if req.Passphrase != "" {
			dp.Warnings = append(dp.Warnings, "An open network has no passphrase, so the one given is not used.")
		}
	} else {
		if secret == "" {
			secret = "wifi-" + strings.Trim(keyChars.ReplaceAllString(req.SSID, "-"), "-")
		}
		stored, known := "", false
		for _, k := range cfg.Keystore.Keys.Key {
			if k.Name == secret {
				stored, known = k.Clear, true
			}
		}
		want := base64.StdEncoding.EncodeToString([]byte(req.Passphrase))
		switch {
		case req.Passphrase == "" && !known:
			return fmt.Errorf("a passphrase is needed, there is none for this SSID on the device")
		case req.Passphrase != "" && stored != want:
			body["ietf-keystore:keystore"] = map[string]any{"symmetric-keys": map[string]any{"symmetric-key": []any{map[string]any{
				"name":                    secret,
				"key-format":              "infix-crypto-types:passphrase-key-format",
				"cleartext-symmetric-key": want,
			}}}}
			if known {
				dp.Changes = append(dp.Changes, fmt.Sprintf("change the passphrase in the keystore, %s", secret))
			} else {
				dp.Changes = append(dp.Changes, fmt.Sprintf("put the passphrase in the keystore as %s", secret))
			}
		}
	}

	// Band steering is done by the 2.4 GHz access point, and only
	// when the device has the SSID on a higher band too.
	low, high := false, ""
	for _, m := range members {
		if m.Band == "2.4GHz" {
			low = true
		} else if high == "" || m.Band == "5GHz" {
			high = m.Band
		}
	}
	steer := low && high != ""

	var comps []any
	for _, r := range radios {
		if r.set && slices.ContainsFunc(members, func(m *member) bool { return m.Radio == r.name }) {
			comps = append(comps, map[string]any{
				"name": r.name, "class": "infix-hardware:wifi",
				"infix-hardware:wifi-radio": map[string]any{"band": r.band},
			})
		}
	}
	if len(comps) > 0 {
		body["ietf-hardware:hardware"] = map[string]any{"component": comps}
	}

	dp.fresh = map[string]string{}
	for _, m := range members {
		dp.Interfaces = append(dp.Interfaces, m.Interface)
		ap := map[string]any{}
		sec := map[string]any{}
		roam := map[string]any{}
		cur := m.cur
		if cur == nil {
			cur = &apConfig{}
			ap["ssid"] = req.SSID
			dp.fresh[m.Name] = "infix-if-type:wifi"
			dp.Changes = append(dp.Changes, fmt.Sprintf("create %s on %s, %s, with the SSID %s", m.Name, m.Radio, m.Band, req.SSID))
		}
		was := cur.Security.Mode
		if was == "" {
			was = "auto"
		}
		if m.New || was != mode {
			sec["mode"] = mode
			if !m.New {
				dp.Changes = append(dp.Changes, fmt.Sprintf("%s: security %s, it was %s", m.Name, mode, was))
			}
		}
		if secret != "" && cur.Security.Secret != secret {
			sec["secret"] = secret
		}
		if req.Roaming {
			var turned []string
			if cur.Roaming.K == nil {
				roam["dot11k"] = map[string]any{}
				turned = append(turned, "802.11k")
			}
			if mode != "open" && (cur.Roaming.R == nil || cur.Roaming.R.Domain != "hash") {
				roam["dot11r"] = map[string]any{"mobility-domain": "hash"}
				turned = append(turned, "802.11r")
			}
			if cur.Roaming.V == nil {
				roam["dot11v"] = map[string]any{}
				turned = append(turned, "802.11v")
			}
			if len(turned) > 0 && !m.New {
				dp.Changes = append(dp.Changes, fmt.Sprintf("%s: turn on roaming, %s", m.Name, strings.Join(turned, ", ")))
			}
		}
		// Steering is on when 802.11v is, unless it is said not to be.
		if steer {
			on := cur.Roaming.V != nil && (cur.Roaming.V.Steering == nil || *cur.Roaming.V.Steering)
			switch {
			case req.Steering && !on:
				roam["dot11v"] = map[string]any{"band-steering": true}
				if m.Band == "2.4GHz" {
					dp.Changes = append(dp.Changes, fmt.Sprintf("%s: steer clients that can to %s", m.Name, high))
				}
			case !req.Steering && (on || roam["dot11v"] != nil):
				roam["dot11v"] = map[string]any{"band-steering": false}
				if on && m.Band == "2.4GHz" {
					dp.Changes = append(dp.Changes, fmt.Sprintf("%s: stop steering clients to %s", m.Name, high))
				}
			}
		}
		if len(sec) > 0 {
			ap["security"] = sec
		}
		if len(roam) > 0 {
			ap["roaming"] = roam
		}
		if len(ap) == 0 {
			continue
		}
		w := map[string]any{"access-point": ap}
		entry := map[string]any{"name": m.Name, "infix-interfaces:wifi": w}
		if m.New {
			w["radio"] = m.Radio
			entry["type"] = "infix-if-type:wifi"
		}
		dp.wifi = append(dp.wifi, entry)
	}
	if req.Roaming && len(members) > 0 {
		news := 0
		for _, m := range members {
			if m.New {
				news++
			}
		}
		if news > 0 {
			dp.Changes = append(dp.Changes, "roaming on, 802.11k, r and v")
			if mode == "open" {
				dp.Changes[len(dp.Changes)-1] = "roaming on, 802.11k and v. 802.11r needs a passphrase"
			}
		}
	}
	dp.edit = body

	if dp.VID == 0 {
		return dp.plain()
	}
	return nil
}

// plain puts the new access points in the bridge as it is, for an SSID
// that is given no VLAN.
func (dp *DevicePlan) plain() error {
	var bridges []*cfgIf
	byName := map[string]*cfgIf{}
	for _, i := range dp.cfg.Interfaces.Interface {
		byName[i.Name] = i
		if i.isBridge() {
			bridges = append(bridges, i)
		}
	}
	sort.Slice(bridges, func(a, b int) bool { return bridges[a].Name < bridges[b].Name })
	// The bridge the SSID is in already, or else the first one.
	var br *cfgIf
	for _, m := range dp.Interfaces {
		if i := byName[m.Name]; i != nil && i.Port != nil && br == nil {
			br = byName[i.Port.Bridge]
		}
	}
	fresh := slices.ContainsFunc(dp.Interfaces, func(m Interface) bool { return m.New })
	if !fresh {
		return nil
	}
	if br == nil && len(bridges) > 0 {
		br = bridges[0]
	}
	if br == nil {
		return fmt.Errorf("there is no bridge to put the access point in. Give a VLAN, or make a bridge on the device first")
	}
	if br.Bridge != nil && br.Bridge.VLANs != nil && len(br.Bridge.VLANs.VLAN) > 0 {
		return fmt.Errorf("%s filters on VLAN, so the SSID has to be given a VLAN to be in", br.Name)
	}
	dp.Bridge = br.Name
	for _, e := range dp.wifi {
		if name := e["name"].(string); dp.fresh[name] != "" {
			e["infix-interfaces:bridge-port"] = map[string]any{"bridge": br.Name}
			dp.Changes = append(dp.Changes, fmt.Sprintf("add %s to %s", name, br.Name))
		}
	}
	return nil
}

// route works out where VLAN vid goes: from every access point that
// uses it to the uplink, or no further than the access point when there
// is no uplink. The switches on the way are added to the plan.
func (p *Plan) route(ctx context.Context, g *topology.Graph, req *Request, aps []*DevicePlan, vid int, dial vlan.Dial) {
	hops := map[string]*vlan.Hop{}
	var order []string
	type ends struct{ a, b topology.End }
	links := map[ends]bool{}
	hop := func(node string) *vlan.Hop {
		if hops[node] == nil {
			hops[node] = &vlan.Hop{Node: node, Untagged: []string{}, Tagged: []string{}}
			order = append(order, node)
		}
		return hops[node]
	}
	add := func(list *[]string, port string) {
		if !slices.Contains(*list, port) {
			*list = append(*list, port)
		}
	}
	for _, dp := range aps {
		if dp.VID != vid || dp.Error != "" || len(dp.Interfaces) == 0 {
			continue
		}
		own := hop(dp.Node)
		for _, i := range dp.Interfaces {
			add(&own.Untagged, i.Name)
		}
		if req.Uplink == nil {
			continue
		}
		first := dp.Interfaces[0].Name
		rh, rl, warnings, err := vlan.RouteNew(g, vlan.Request{A: *req.Uplink, B: topology.End{Node: dp.Node, Port: first}, VID: vid, Shortest: !req.Redundant})
		if err != nil {
			dp.Error = err.Error()
			continue
		}
		for _, w := range warnings {
			if !slices.Contains(p.Warnings, w) {
				p.Warnings = append(p.Warnings, w)
			}
		}
		for _, h := range rh {
			to := hop(h.Node)
			for _, port := range h.Untagged {
				add(&to.Untagged, port)
			}
			for _, port := range h.Tagged {
				add(&to.Tagged, port)
			}
		}
		for _, l := range rl {
			if !links[ends{l.A, l.B}] {
				links[ends{l.A, l.B}] = true
				p.Links = append(p.Links, l)
			}
		}
	}
	if up := req.Uplink; up != nil && req.UplinkTagged && hops[up.Node] != nil {
		add(&hops[up.Node].Tagged, up.Port)
	}
	// A port that one route leaves untagged and another one tags is a
	// link that carries the VLAN.
	loop := vlan.Looped(p.linksOf(func(l topology.Link) bool { return links[ends{l.A, l.B}] }))
	for _, node := range order {
		h := hops[node]
		h.Untagged = slices.DeleteFunc(h.Untagged, func(port string) bool { return slices.Contains(h.Tagged, port) })
		h.Loop = loop
		var ap *DevicePlan
		for _, dp := range aps {
			if dp.Node == node && dp.VID == vid && dp.Error == "" {
				ap = dp
			}
		}
		if ap != nil {
			ap.hop = vlan.PlanHop(ctx, g, *h, vid, dial, ap.fresh)
			ap.Bridge, ap.FilterOn = ap.hop.Bridge, ap.hop.FilterOn
			ap.Changes = append(ap.Changes, ap.hop.Changes...)
			ap.Warnings = append(ap.Warnings, ap.hop.Warnings...)
			ap.Error = ap.hop.Error
			continue
		}
		vp := vlan.PlanHop(ctx, g, *h, vid, dial, nil)
		p.Devices = append(p.Devices, &DevicePlan{
			Node: node, Label: vp.Label, VID: vid, Bridge: vp.Bridge, Changes: vp.Changes,
			Warnings: vp.Warnings, Error: vp.Error, FilterOn: vp.FilterOn, hop: vp,
		})
	}
	if req.Uplink != nil {
		return
	}
	// Without an uplink the VLAN is only as far as it was before.
	for _, dp := range aps {
		if dp.VID != vid || dp.Error != "" {
			continue
		}
		reaches := false
		for _, i := range dp.cfg.Interfaces.Interface {
			if i.Name != dp.Bridge || i.Bridge == nil || i.Bridge.VLANs == nil {
				continue
			}
			for _, v := range i.Bridge.VLANs.VLAN {
				if v.VID != vid {
					continue
				}
				for _, port := range slices.Concat(v.Tagged, v.Untagged) {
					if !slices.ContainsFunc(dp.Interfaces, func(m Interface) bool { return m.Name == port }) {
						reaches = true
					}
				}
			}
		}
		if !reaches {
			dp.Warnings = append(dp.Warnings, fmt.Sprintf(
				"VLAN %d has no other port here. The clients reach nothing but each other until the VLAN is taken further, with an uplink here or with New VLAN.", vid))
		}
	}
}

func (p *Plan) linksOf(in func(topology.Link) bool) []topology.Link {
	var out []topology.Link
	for _, l := range p.Links {
		if in(l) {
			out = append(out, l)
		}
	}
	return out
}

// keyPath says when access points cannot hand a roaming client's keys
// to each other. On a bridge that filters on VLAN they do that in the
// VLAN of the SSID, from an interface with an address there.
func (dp *DevicePlan) keyPath() {
	if dp.Error != "" || dp.VID == 0 || dp.cfg == nil {
		return
	}
	for _, i := range dp.cfg.Interfaces.Interface {
		if i.VLAN != nil && i.VLAN.ID == dp.VID && i.VLAN.Lower == dp.Bridge && len(i.IPv4.Address)+len(i.IPv6.Address) > 0 {
			return
		}
	}
	dp.Warnings = append(dp.Warnings, fmt.Sprintf(
		"For a client to roam fast, the access points hand its keys to each other in VLAN %d, and that takes an address in the VLAN on each of them. There is none here. Set one up with IP network on a VLAN.", dp.VID))
}

// finish puts the wifi part and the VLAN part of an access point
// together into the one change that is written.
func (dp *DevicePlan) finish() {
	var ifs []map[string]any
	if dp.hop != nil {
		ifs = dp.hop.Edit()
	}
	for _, w := range dp.wifi {
		at := slices.IndexFunc(ifs, func(i map[string]any) bool { return i["name"] == w["name"] })
		if at < 0 {
			ifs = append(ifs, w)
		} else {
			merge(ifs[at], w)
		}
	}
	if len(ifs) > 0 {
		dp.edit["ietf-interfaces:interfaces"] = map[string]any{"interface": ifs}
	}
	if len(dp.edit) == 0 {
		dp.edit = nil
	}
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			if cur, ok := dst[k].(map[string]any); ok {
				merge(cur, sub)
				continue
			}
		}
		dst[k] = v
	}
}

// pending reports whether there is anything to write.
func (dp *DevicePlan) pending() bool {
	if dp.AP {
		return dp.edit != nil
	}
	return dp.hop != nil && dp.hop.Edit() != nil
}

// writeTimeout is how long an access point may take to answer a change.
const writeTimeout = 90 * time.Second

// VerifyWait is how long an access point may take to show with its
// SSID. A radio that gets one more interface starts again, and that
// takes far longer than a bridge takes to move a port. A variable, so
// the tests do not have to sit it out.
var VerifyWait = 90 * time.Second

func (dp *DevicePlan) write(ctx context.Context, c *restconf.Client) error {
	if !dp.AP {
		return dp.hop.Write(ctx, c, dp.VID)
	}
	// The passphrase, the radio and the interfaces go in one change,
	// since each of them is refused without the others.
	//
	// The device answers when the radios are up again with the change,
	// which takes longer than reading it does. A request that is given
	// up on is reported as failed while the device carries on with it.
	c.SetTimeout(writeTimeout)
	if err := c.Patch(ctx, "/ds/ietf-datastores:running", dp.edit); err != nil {
		return err
	}
	if err := dp.verify(ctx, c); err != nil {
		return err
	}
	if dp.hop != nil && dp.hop.Edit() != nil {
		return dp.hop.Verify(ctx, c, dp.VID)
	}
	return nil
}

type operIf struct {
	Name string `json:"name"`
	Wifi struct {
		AP struct {
			SSID string `json:"ssid"`
		} `json:"access-point"`
	} `json:"infix-interfaces:wifi"`
}

// verify waits for the access points to show in operational state
// with the SSID. A device can take the configuration and still not
// start the radio.
func (dp *DevicePlan) verify(ctx context.Context, c *restconf.Client) error {
	deadline := time.Now().Add(VerifyWait)
	for {
		var oper struct {
			Interfaces struct {
				Interface []operIf `json:"interface"`
			} `json:"ietf-interfaces:interfaces"`
		}
		missing := "its state could not be read"
		if err := c.GetOper(ctx, "ietf-interfaces:interfaces", &oper); err == nil {
			missing = ""
			for _, m := range dp.Interfaces {
				if !slices.ContainsFunc(oper.Interfaces.Interface, func(i operIf) bool {
					return i.Name == m.Name && i.Wifi.AP.SSID == dp.ssid
				}) {
					missing = fmt.Sprintf("%s is not an access point with the SSID %s", m.Name, dp.ssid)
					break
				}
			}
			if missing == "" {
				return nil
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the device took the configuration but did not put it into effect: %s. "+
				"Its configuration and what it does now differ. The log on the device says why", missing)
		}
		time.Sleep(VerifyWait / 64)
	}
}

// Apply writes the plan to running config, one device at a time, and
// stops at the first failure. The devices are written to in the order
// of vlan.FarFirst. An access point can then be sending for a moment
// before the switches on the way carry its VLAN, which is better than
// one that is never written to because a switch in front of it went
// away. With save, running is copied to startup on each device that was
// written.
func Apply(ctx context.Context, p *Plan, dial vlan.Dial, save bool, dist map[string]int) []vlan.Outcome {
	out := make([]vlan.Outcome, len(p.Devices))
	failed := !p.OK
	for _, i := range vlan.FarFirst(dist, len(p.Devices), func(i int) string { return p.Devices[i].Node }) {
		dp := p.Devices[i]
		o := vlan.Outcome{Node: dp.Node, Label: dp.Label}
		switch {
		case failed:
			o.Status = "skipped"
		case !dp.pending():
			o.Status = "unchanged"
		default:
			c, err := dial(dp.Node)
			if err == nil {
				err = dp.write(ctx, c)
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
