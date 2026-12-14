// Package server is the HTTP API used by the web UI.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/topology"
	"github.com/mattiaswal/koll/internal/vlan"
)

type probe struct {
	info *device.Info
	err  string
	// denied is set when the device refused the login.
	denied bool
	// cert is the certificate the device showed, see Server.client.
	cert string
}

type Server struct {
	// cur is the project that is open, see proj.
	cur atomic.Pointer[project.Project]
	// projects is the directory the user picks a project from at the
	// start, see Choose. Empty when the project was given.
	projects string
	// chosen is set when a project has been picked there.
	chosen  bool
	opening sync.Mutex
	mux     *http.ServeMux
	// upgrading is set while an upgrade is being received, before it
	// is there as s.upgrade.
	upgrading bool
	// hosts is the host names requests may be made to, see GuardHost.
	// Nil means any.
	hosts []string
	// key is what a request has to carry, see RequireKey. Empty means
	// nothing.
	key string

	// SSHAddr gives the SSH address for a device address. The default
	// is the same host on port 22.
	SSHAddr func(address string) string
	// LocalAddr gives the address of this machine that a device can
	// reach it on, for a device with older software to fetch an
	// upgrade file from.
	LocalAddr func(address string) (string, error)
	// Version is what this build of Koll is, for the page to show.
	Version string
	// Origin is the map node this machine is at, for working out
	// which devices are behind which. Empty means find it: the
	// unmanaged node with one of this machine's addresses or its name.
	Origin string

	mu      sync.Mutex
	probes  map[string]probe
	upgrade *Upgrade // the latest upgrade, running or finished

	feed feed
}

// New returns the API handler. ui is the built web frontend.
func New(proj *project.Project, ui fs.FS) *Server {
	s := &Server{mux: http.NewServeMux(), probes: map[string]probe{}, SSHAddr: sshAddr, LocalAddr: localAddr}
	s.cur.Store(proj)
	s.mux.HandleFunc("GET /api/projects", s.listProjects)
	s.mux.HandleFunc("POST /api/project/open", s.openProject)
	s.mux.HandleFunc("GET /api/topology", s.getTopology)
	s.mux.HandleFunc("POST /api/refresh", s.refresh)
	s.mux.HandleFunc("POST /api/devices", s.addDevice)
	s.mux.HandleFunc("POST /api/login", s.login)
	s.mux.HandleFunc("POST /api/neighbors", s.tryNeighbors)
	s.mux.HandleFunc("POST /api/project/unlock", s.unlockProject)
	s.mux.HandleFunc("POST /api/project/password", s.setProjectPassword)
	s.mux.HandleFunc("DELETE /api/devices/{id}", s.removeDevice)
	s.mux.HandleFunc("PUT /api/layout", s.putLayout)
	s.mux.HandleFunc("GET /api/console/{id}", s.console)
	s.mux.HandleFunc("GET /api/events", s.events)
	s.mux.HandleFunc("GET /api/backup", s.backup)
	s.mux.HandleFunc("POST /api/restore", s.restore)
	s.mux.HandleFunc("POST /api/save", s.saveConfig)
	s.mux.HandleFunc("POST /api/network/plan", s.previewNetwork)
	s.mux.HandleFunc("POST /api/network/apply", s.applyNetwork)
	s.mux.HandleFunc("POST /api/address/plan", s.previewAddress)
	s.mux.HandleFunc("POST /api/address/apply", s.applyAddress)
	s.mux.HandleFunc("POST /api/ports/unused", s.listUnusedPorts)
	s.mux.HandleFunc("POST /api/ports/disable", s.disablePorts)
	s.mux.HandleFunc("POST /api/ports/shelve", s.shelvePorts)
	s.mux.HandleFunc("GET /api/upgrade", s.getUpgrade)
	s.mux.HandleFunc("POST /api/upgrade", s.startUpgrade)
	s.mux.HandleFunc("POST /api/upgrade/cancel", s.cancelUpgrade)
	s.mux.HandleFunc("POST /api/vlan/route", s.routeVLAN)
	s.mux.HandleFunc("POST /api/vlan/plan", s.planVLAN)
	s.mux.HandleFunc("POST /api/vlan/apply", s.applyVLAN)
	s.mux.HandleFunc("POST /api/wifi/plan", s.planWifi)
	s.mux.HandleFunc("POST /api/wifi/apply", s.applyWifi)
	s.mux.Handle("/", http.FileServerFS(ui))
	return s
}

// writing is the context for changing devices on behalf of a request.
// It does not end when the request does. A page that is closed or
// loaded again in the middle of a change must not leave the change on
// some of the switches and not on the rest.
func writing(r *http.Request) context.Context {
	return context.WithoutCancel(r.Context())
}

// labelOf is what a device is called on the page: its hostname when it
// has been read and has one, else its address.
func labelOf(d project.Device, info *device.Info) string {
	if info != nil && info.Hostname != "" {
		return info.Hostname
	}
	return d.Address
}

// hostPart is the host in a device address, without scheme, port or
// brackets.
func hostPart(address string) string {
	host := address
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.knownHost(sameOrigin(s.keyed(s.mux))).ServeHTTP(w, r)
}

// KeyHeader is the header a request carries its key in.
const KeyHeader = "X-Koll-Key"

// RequireKey makes the server refuse what does not carry the key: in
// the header, or as key in the query where a header cannot be set, as
// for a stream of events and a WebSocket.
//
// The UI has no login, and localhost is every user of the machine.
// Without the key any of them could configure the network and get a
// shell on the devices. The page itself is served to anyone. There is
// nothing in it.
func (s *Server) RequireKey(key string) {
	s.key = key
}

func (s *Server) keyed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.key != "" && strings.HasPrefix(r.URL.Path, "/api/") {
			got := r.Header.Get(KeyHeader)
			if got == "" {
				got = r.URL.Query().Get("key")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.key)) != 1 {
				fail(w, http.StatusUnauthorized, "this needs the key Koll was started with. Open the address Koll gave when it started, the one that ends in #key=")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// ProbeAll reads every device in the project, in parallel.
func (s *Server) ProbeAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range s.proj().Devices() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.readInto(ctx, d)
		}()
	}
	wg.Wait()
	s.changed() // once for them all, the pages read everything anyway
}

func (s *Server) read(ctx context.Context, d project.Device) probe {
	if d.Username == "" {
		return probe{err: "Not logged in."}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	c := s.client(d)
	info, err := device.Probe(ctx, c)
	if err != nil {
		var re *restconf.Error
		denied := errors.As(err, &re) && (re.Status == http.StatusUnauthorized || re.Status == http.StatusForbidden)
		return probe{err: err.Error(), denied: denied}
	}
	return probe{info: info, cert: c.Cert()}
}

func (s *Server) probe(ctx context.Context, d project.Device) {
	s.readInto(ctx, d)
	// Whoever asked for the read gets it in the answer. Other pages,
	// and reads nobody asked for, as when the tool starts, do not.
	s.changed()
}

func (s *Server) readInto(ctx context.Context, d project.Device) {
	p := s.read(ctx, d)
	s.mu.Lock()
	s.probes[d.ID] = p
	s.mu.Unlock()
}

// reach tries a device on each of the addresses, all at once, and
// gives the first of them that answers, in the order they were given.
// A neighbor advertises one address, and that is not always one that
// can be reached from here.
func (s *Server) reach(ctx context.Context, like project.Device, addrs []string) (project.Device, probe, bool) {
	probes := make([]probe, len(addrs))
	var wg sync.WaitGroup
	for i, a := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			probes[i] = s.read(ctx, project.Device{Address: a, Username: like.Username, Password: like.Password, VerifyTLS: like.VerifyTLS})
		}()
	}
	wg.Wait()
	for i, a := range addrs {
		if probes[i].info != nil {
			// It is added with the certificate it answered with.
			return project.Device{Address: a, Username: like.Username, Password: like.Password, VerifyTLS: like.VerifyTLS, TLSCert: probes[i].cert}, probes[i], true
		}
	}
	return project.Device{}, probe{}, false
}

// Spread tries the credentials of device from on its LLDP neighbors
// that are not managed yet, on every address they may have. Each one
// that answers is added, and its neighbors are tried in turn. One that
// does not answer stays on the map as unmanaged, for the user to add
// with other credentials.
//
// The login goes to whatever a neighbor says its address is. So this
// is for a network that is known, as the ones Koll starts itself, and
// for a user who has asked for it, see tryNeighbors.
func (s *Server) Spread(ctx context.Context, from project.Device) {
	tried := map[string]bool{}
	queue := []project.Device{from}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]

		var cands [][]string
		for _, n := range neighbors(s.topology().Graph, func(id string) bool { return id == d.ID }) {
			var addrs []string
			for _, a := range n.addrs {
				if !tried[a] {
					tried[a] = true
					addrs = append(addrs, a)
				}
			}
			if len(addrs) > 0 {
				cands = append(cands, addrs)
			}
		}

		found := make([]*project.Device, len(cands))
		probes := make([]probe, len(cands))
		var wg sync.WaitGroup
		for i, addrs := range cands {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c, p, ok := s.reach(ctx, d, addrs); ok {
					found[i], probes[i] = &c, p
				}
			}()
		}
		wg.Wait()
		for i, c := range found {
			if c == nil {
				continue
			}
			c, err := s.proj().Add(*c)
			if err != nil {
				continue
			}
			s.mu.Lock()
			s.probes[c.ID] = probes[i]
			s.mu.Unlock()
			s.changed()
			queue = append(queue, c)
		}
	}
}

// Topology is what a UI is told about the network: the map, and how
// the tool stands to each device. The page and the terminal both read
// it, as they do the other answers that have a type of their own
// here, so that there is one place that says what is in them.
type Topology struct {
	*topology.Graph
	Layout map[string]project.Pos `json:"layout"`
	// Followed is the devices that have a notification stream open,
	// and so show changes as they happen. The others are as they were
	// when they were last read.
	Followed []string `json:"followed"`
	// Locked is the devices that need a login: those that have none,
	// as all of them when the tool has just started, and those that
	// refused the one they have.
	Locked []string `json:"locked"`
	// Project says what the project is called and how its logins are
	// kept.
	Project ProjectState `json:"project"`
	// Version is what this build of Koll is.
	Version string `json:"version,omitempty"`
	// Neighbors is the LLDP neighbors that are not managed and that
	// the login of the device next to them can be tried on, when the
	// user says so.
	Neighbors []Neighbor `json:"neighbors"`
}

// Neighbor is a device that is not managed, next to one that is. It
// says itself what it is called and where it is reached, and nothing
// proves either. A login tried on it is sent to that address, so that
// is only done when the user has seen what is asked for and where it
// sits.
type Neighbor struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Address string `json:"address"`
	// Via is the managed device it is next to, and the port there.
	Via string `json:"via"`
	// From is that device, whose login is tried.
	From string `json:"from"`

	addrs []string
}

// neighbors finds them in a map. What is only known by its MAC address
// is a phone or a PC as a rule, and is never among them.
func neighbors(g *topology.Graph, loggedIn func(id string) bool) []Neighbor {
	nodes := map[string]topology.Node{}
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	out := []Neighbor{}
	seen := map[string]bool{}
	for _, l := range g.Links {
		for _, e := range [][2]topology.End{{l.A, l.B}, {l.B, l.A}} {
			near, far := nodes[e[0].Node], nodes[e[1].Node]
			if !near.Managed || !loggedIn(near.ID) || far.Managed || far.Found != "" || len(far.Addresses) == 0 || seen[far.ID] {
				continue
			}
			seen[far.ID] = true
			out = append(out, Neighbor{
				ID: far.ID, Label: far.Label, Address: far.Addresses[0],
				Via: strings.TrimSpace(near.Label + " " + e[0].Port), From: near.ID,
				addrs: far.Addresses,
			})
		}
	}
	return out
}

// ProjectState is the project as the user sees it. Name is empty for a
// project that is not kept in a file, which can have no password.
// Sealed is a project whose password has not been given since the
// start, so that the logins in its file cannot be read yet.
type ProjectState struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
	Sealed    bool   `json:"sealed"`
	// Choose is set when no project is open yet, and the user is to
	// pick one.
	Choose bool `json:"choose,omitempty"`
}

func (s *Server) topology() Topology {
	var devs []topology.Device
	locked := []string{}
	s.mu.Lock()
	for _, d := range s.proj().Devices() {
		p := s.probes[d.ID]
		if d.Username == "" || p.denied {
			locked = append(locked, d.ID)
		}
		devs = append(devs, topology.Device{ID: d.ID, Address: d.Address, Info: p.info, Error: p.err})
	}
	s.mu.Unlock()
	followed := []string{}
	s.feed.mu.Lock()
	for id := range s.feed.live {
		followed = append(followed, id)
	}
	s.feed.mu.Unlock()
	slices.Sort(followed)
	s.opening.Lock()
	choose := s.projects != "" && !s.chosen
	s.opening.Unlock()
	state := ProjectState{s.proj().Name(), s.proj().Protected(), s.proj().Sealed(), choose}
	g := topology.Build(devs)
	s.namePorts(g)
	in := func(id string) bool { return !slices.Contains(locked, id) }
	return Topology{g, s.proj().Layout(), followed, locked, state, s.Version, neighbors(g, in)}
}

func (s *Server) getTopology(w http.ResponseWriter, r *http.Request) {
	reply(w, s.topology())
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	s.ProbeAll(r.Context())
	reply(w, s.topology())
}

func (s *Server) addDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Address  string `json:"address"`
		Username string `json:"username"`
		Password string `json:"password"`
		// Like names a device to copy credentials from, for adding a
		// neighbor found through LLDP.
		Like string `json:"like"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	d := project.Device{
		Address:  strings.TrimSpace(req.Address),
		Username: req.Username,
		Password: req.Password,
	}
	if d.Address == "" {
		fail(w, http.StatusBadRequest, "address is required")
		return
	}
	if req.Like == "" && d.Username == "" {
		fail(w, http.StatusBadRequest, "user is required")
		return
	}
	if req.Like != "" {
		src, ok := s.proj().Device(req.Like)
		if !ok {
			fail(w, http.StatusBadRequest, "no device "+req.Like)
			return
		}
		if src.Username == "" {
			fail(w, http.StatusBadRequest, "not logged in to that device")
			return
		}
		d.Username, d.Password, d.VerifyTLS = src.Username, src.Password, src.VerifyTLS
		// A neighbor from the map. The address it was shown with is
		// the one it advertises. If it does not answer there, it may
		// on another of its addresses.
		for _, n := range s.topology().Graph.Nodes {
			if n.Managed || !slices.Contains(n.Addresses, d.Address) {
				continue
			}
			addrs := append([]string{d.Address}, slices.DeleteFunc(slices.Clone(n.Addresses), func(a string) bool { return a == d.Address })...)
			if found, _, ok := s.reach(r.Context(), d, addrs); ok {
				d.Address, d.TLSCert = found.Address, found.TLSCert
			}
			break
		}
	}
	d, err := s.proj().Add(d)
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	// The login is not tried on its neighbors from here. They are in
	// the answer, for the user to say which of them to try.
	s.probe(r.Context(), d)
	reply(w, s.topology())
}

// tryNeighbors tries the login of a managed device on the neighbors
// the user picked, and adds those that take it. With deep set it goes
// on to the neighbors found behind them, and theirs, without asking.
func (s *Server) tryNeighbors(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nodes []string `json:"nodes"`
		Deep  bool     `json:"deep"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	var picked []Neighbor
	for _, n := range s.topology().Neighbors {
		if slices.Contains(req.Nodes, n.ID) {
			picked = append(picked, n)
		}
	}
	added := make([]*project.Device, len(picked))
	var wg sync.WaitGroup
	for i, n := range picked {
		from, ok := s.proj().Device(n.From)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, p, ok := s.reach(r.Context(), from, n.addrs)
			if !ok {
				return
			}
			if c, err := s.proj().Add(c); err == nil {
				s.mu.Lock()
				s.probes[c.ID] = p
				s.mu.Unlock()
				added[i] = &c
			}
		}()
	}
	wg.Wait()
	count := 0
	for _, c := range added {
		if c == nil {
			continue
		}
		count++
		if req.Deep {
			s.Spread(r.Context(), *c)
		}
	}
	s.changed()
	reply(w, map[string]any{"added": count, "topology": s.topology()})
}

// login tries a user and password on every device that needs a login.
// The devices are kept in the project file. Their logins are only kept
// there when the project has a password, so without one this is how
// the tool gets them each time it is started. A device
// that refuses is left as it was, to be asked for again. One that does
// not answer at all gets the login, there is nothing to tell that it
// is wrong.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Username == "" {
		fail(w, http.StatusBadRequest, "user is required")
		return
	}
	locked := s.topology().Locked
	var wg sync.WaitGroup
	for _, d := range s.proj().Devices() {
		if !slices.Contains(locked, d.ID) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.Username, d.Password = req.Username, req.Password
			p := s.read(r.Context(), d)
			if p.denied {
				return
			}
			s.proj().SetLogin(d.ID, d.Username, d.Password)
			s.mu.Lock()
			s.probes[d.ID] = p
			s.mu.Unlock()
		}()
	}
	wg.Wait()
	s.changed()
	reply(w, s.topology())
}

// unlockProject takes the project password and reads the devices with
// the logins that it opens. It does not wait for them. A network can
// take a while to read, and the page has nothing to show for it until
// then. Each device shows as it has been read.
func (s *Server) unlockProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	got, err := s.proj().Unlock(req.Password)
	if errors.Is(err, project.ErrWrongPassword) {
		fail(w, http.StatusForbidden, err.Error())
		return
	}
	if err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	for _, d := range got {
		// The request is over long before the device has answered.
		go s.probe(context.Background(), d)
	}
	s.changed()
	reply(w, s.topology())
}

// setProjectPassword gives the project a password, changes it, or with
// an empty one takes it away.
func (s *Server) setProjectPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.proj().SetPassword(req.Password); err != nil {
		fail(w, http.StatusConflict, err.Error())
		return
	}
	s.changed()
	reply(w, s.topology())
}

func (s *Server) removeDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.proj().Remove(id); err != nil {
		fail(w, http.StatusNotFound, err.Error())
		return
	}
	s.mu.Lock()
	delete(s.probes, id)
	s.mu.Unlock()
	s.changed()
	reply(w, s.topology())
}

func (s *Server) putLayout(w http.ResponseWriter, r *http.Request) {
	var pos map[string]project.Pos
	if err := json.NewDecoder(r.Body).Decode(&pos); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.proj().SetLayout(pos); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) dial(node string) (*restconf.Client, error) {
	d, ok := s.proj().Device(node)
	if !ok {
		return nil, fmt.Errorf("no device %s", node)
	}
	return s.client(d), nil
}

// routeVLAN answers which switches and links lie between two ends,
// without reading any switch. The map shows it while the user picks.
func (s *Server) routeVLAN(w http.ResponseWriter, r *http.Request) {
	var req vlan.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	hops, links, warnings, err := vlan.Route(s.topology().Graph, req)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	reply(w, map[string]any{"hops": hops, "links": links, "warnings": warnings})
}

func (s *Server) planVLAN(w http.ResponseWriter, r *http.Request) {
	var req vlan.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := vlan.Make(r.Context(), s.topology().Graph, req, s.dial)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.markDanger(p)
	reply(w, p)
}

// markDanger finds the switches a VLAN plan would cut the tool off
// from: those where it turns VLAN filtering on, on the bridge that has
// the address the tool reaches the switch on.
func (s *Server) markDanger(p *vlan.Plan) {
	for _, dp := range p.Devices {
		if w := s.cutsOff(dp.Node, dp.Label, dp.Bridge, dp.FilterOn); w != "" {
			dp.Dangerous, p.Dangerous = true, true
			dp.Warnings = append(dp.Warnings, w)
		}
	}
}

// cutsOff gives the warning for a switch where VLAN filtering is
// turned on, on the bridge that has the address the tool reaches the
// switch on. It is empty when the tool is not cut off.
func (s *Server) cutsOff(node, label, bridge string, filterOn bool) string {
	d, ok := s.proj().Device(node)
	own, isIP := hostOf(d.Address)
	if !filterOn || !ok || !isIP {
		return ""
	}
	s.mu.Lock()
	info := s.probes[d.ID].info
	s.mu.Unlock()
	if info == nil {
		return ""
	}
	for _, i := range info.Interfaces {
		if i.Name != bridge {
			continue
		}
		for _, a := range i.Addresses {
			if pfx, err := netip.ParsePrefix(a); err == nil && pfx.Addr().Unmap() == own {
				return fmt.Sprintf(
					"The tool reaches %s on %s, which is on %s. This change cuts the tool off from it, and from what is only reached through it.",
					label, own, bridge)
			}
		}
	}
	return ""
}

// applyVLAN plans again from what the switches have now, so a preview
// that has gone stale is never written.
func (s *Server) applyVLAN(w http.ResponseWriter, r *http.Request) {
	var req struct {
		vlan.Request
		Save bool `json:"save"`
		// Confirm has to be set to apply a plan that is marked as
		// dangerous.
		Confirm bool `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := vlan.Make(r.Context(), s.topology().Graph, req.Request, s.dial)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.markDanger(p); p.Dangerous && !req.Confirm {
		fail(w, http.StatusConflict, "this change can cut the tool off from a switch and has to be confirmed")
		return
	}
	if !p.OK {
		fail(w, http.StatusConflict, "the plan has errors, nothing was applied")
		return
	}
	reply(w, map[string]any{"plan": p, "results": vlan.Apply(writing(r), p, s.dial, req.Save, s.distances())})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// Interfaces gives the interfaces of this machine. Tests set it.
var Interfaces = net.Interfaces

// namePorts gives the ports of this machine their names. A computer
// tells its neighbors the MAC address of the port, and a device does
// not pass on the description it sends along, so the name is only
// known here.
func (s *Server) namePorts(g *topology.Graph) {
	me := s.origin(g)
	if len(me) == 0 {
		return
	}
	ifs, err := Interfaces()
	if err != nil {
		return
	}
	names := map[string]string{}
	for _, i := range ifs {
		if len(i.HardwareAddr) > 0 {
			names[i.HardwareAddr.String()] = i.Name
		}
	}
	for i := range g.Links {
		for _, e := range []*topology.End{&g.Links[i].A, &g.Links[i].B} {
			if name := names[device.NormMAC(e.Port)]; name != "" && slices.Contains(me, e.Node) {
				e.Port = name
			}
		}
	}
}
