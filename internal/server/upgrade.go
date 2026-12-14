package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/topology"
)

// How long each stage of an upgrade may take. They are variables so the
// tests do not have to wait like a real device makes you wait.
var (
	upgradePoll        = 2 * time.Second
	upgradeStartLimit  = 2 * time.Minute  // from the request until the device shows it is installing
	upgradeInstallTime = 30 * time.Minute // download and write
	upgradeBootTime    = 10 * time.Minute // restart until it answers again
	upgradeResend      = 45 * time.Second // before a restart that did not happen is asked for again
	upgradeSettle      = 30 * time.Second // from the installer being done until the boot order shows it
	upgradeBootJitter  = 5 * time.Second  // how far the boot time of one run of a device can move
	upgradeTimeout     = 45 * time.Second // one request to a device during an upgrade
	upgradeReach       = 5 * time.Minute  // how long to keep trying a device that does not answer
	upgradeRetryPause  = 10 * time.Second // between those tries
	upgradePiece       = 512 * 1024       // the most a device takes of the file in one request
	upgradeMax         = 1 << 30          // the largest file a device takes
	// Infix takes ten requests a second from one user, after a burst
	// of 200, and answers 429 to the rest. A software file is some 400
	// pieces. They are sent a little slower than that, which leaves
	// room for the other questions the tool has for the device, also
	// when several files are sent after each other.
	upgradePace = 125 * time.Millisecond
)

// pause waits for d, or less when ctx ends. It reports whether it
// waited it out.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// UpgradeDevice is the progress of one device in an upgrade.
type UpgradeDevice struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Canary bool   `json:"canary,omitempty"`
	// State is waiting, installing, installed, restarting, done,
	// failed or skipped.
	State   string `json:"state"`
	Percent int    `json:"percent,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`

	// order is the boot order before the installation, to put back
	// when the upgrade is cancelled.
	order []string
}

// Upgrade is one mass upgrade: a file, a type of device, and the
// devices of that type. With a canary, that device goes through the
// whole upgrade alone first, and the others are only touched if it
// comes back running the new software.
type Upgrade struct {
	// State is canary, installing, restarting, done, failed or
	// cancelled.
	State string `json:"state"`
	Type  string `json:"type"`
	File  string `json:"file"`
	// Version is the version the file says it holds, when it says.
	Version string           `json:"version,omitempty"`
	Error   string           `json:"error,omitempty"`
	Devices []*UpgradeDevice `json:"devices"`

	mu      sync.Mutex
	path    string // the uploaded file
	token   string
	devs    map[string]project.Device
	serving map[string]net.Listener // by local address
	// parallel is how many devices are sent the file and install it
	// at the same time.
	parallel int
	// early ends when the upgrade is cancelled. It is what is done
	// before a device is told to install that stops for it. From then
	// on the device is on its own way.
	early  context.Context
	cancel context.CancelFunc
}

// over says whether a state is one an upgrade ends in.
func over(state string) bool {
	return slices.Contains([]string{"done", "failed", "cancelled"}, state)
}

// cancelUpgrade stops an upgrade that has not begun to restart devices.
// Until then no device has changed what it runs. Past that point the
// devices go down one after the other, and stopping halfway would leave
// some of them on new software and some on old.
func (s *Server) cancelUpgrade(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	u := s.upgrade
	s.mu.Unlock()
	if u == nil {
		fail(w, http.StatusConflict, "no upgrade is running")
		return
	}
	u.mu.Lock()
	state := u.State
	if state != "restarting" && !over(state) {
		u.cancel()
	}
	u.mu.Unlock()
	switch {
	case over(state):
		fail(w, http.StatusConflict, "the upgrade is already over")
		return
	case state == "restarting":
		fail(w, http.StatusConflict, "the devices are restarting, it is too late to cancel")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(u.snapshot())
}

func (u *Upgrade) set(d *UpgradeDevice, fn func()) {
	u.mu.Lock()
	fn()
	u.mu.Unlock()
}

func (u *Upgrade) snapshot() json.RawMessage {
	u.mu.Lock()
	defer u.mu.Unlock()
	raw, _ := json.Marshal(u)
	return raw
}

// bundleManifest reads what a software file says about itself: the type
// of device it is for and the version it holds. Both are empty for a
// file that does not say, or not in a way that is understood.
//
// A RAUC bundle ends with its signature and, in the last eight bytes,
// the size of it. In the bundle formats Infix uses, the signature has
// the manifest in it as plain text.
func bundleManifest(path string) (compatible, version string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < 8 {
		return "", ""
	}
	var tail [8]byte
	if _, err := f.ReadAt(tail[:], st.Size()-8); err != nil {
		return "", ""
	}
	n := binary.BigEndian.Uint64(tail[:])
	if n == 0 || n > 1<<20 || int64(n)+8 > st.Size() {
		return "", ""
	}
	sig := make([]byte, n)
	if _, err := f.ReadAt(sig, st.Size()-8-int64(n)); err != nil {
		return "", ""
	}
	_, update, found := bytes.Cut(sig, []byte("[update]\n"))
	if !found {
		return "", ""
	}
	for _, line := range strings.Split(string(update[:min(len(update), 1024)]), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		switch {
		case !ok:
			return compatible, version // the end of the section
		case k == "compatible":
			compatible = v
		case k == "version":
			version = v
		}
	}
	return compatible, version
}

// softwareType is what the UI groups devices by for an upgrade.
func softwareType(info *device.Info) string {
	if info == nil || info.Software == nil {
		return ""
	}
	return info.Software.Compatible
}

func (s *Server) getUpgrade(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	u := s.upgrade
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if u == nil {
		w.Write([]byte(`{"state":"idle","devices":[]}`))
		return
	}
	w.Write(u.snapshot())
}

// startUpgrade takes the type, the canary and the file as a multipart
// form, and starts the upgrade in the background. Progress is read with
// GET.
func (s *Server) startUpgrade(w http.ResponseWriter, r *http.Request) {
	// The place is taken before the file is received, which can take
	// minutes. Two pages that start an upgrade at the same time would
	// else both find none running.
	s.mu.Lock()
	busy := s.upgrading || (s.upgrade != nil && !over(s.upgrade.state()))
	if !busy {
		s.upgrading = true
	}
	s.mu.Unlock()
	if busy {
		fail(w, http.StatusConflict, "an upgrade is already running")
		return
	}
	defer func() {
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
	}()

	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	u := &Upgrade{State: "installing", devs: map[string]project.Device{}, serving: map[string]net.Listener{}, parallel: 4}
	u.early, u.cancel = context.WithCancel(context.Background())
	canary := ""
	ok := false
	defer func() {
		if !ok && u.path != "" {
			os.Remove(u.path)
		}
	}()
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		switch part.FormName() {
		case "type":
			v, _ := io.ReadAll(io.LimitReader(part, 1024))
			u.Type = string(v)
		case "canary":
			v, _ := io.ReadAll(io.LimitReader(part, 1024))
			canary = string(v)
		case "parallel":
			v, _ := io.ReadAll(io.LimitReader(part, 16))
			if n, err := strconv.Atoi(string(v)); err == nil {
				u.parallel = n
			}
		case "file":
			u.File = filepath.Base(part.FileName())
			f, err := os.CreateTemp("", "koll-upgrade-")
			if err != nil {
				fail(w, http.StatusInternalServerError, err.Error())
				return
			}
			u.path = f.Name()
			n, err := io.Copy(f, part)
			f.Close()
			if err != nil {
				fail(w, http.StatusBadRequest, "upload: "+err.Error())
				return
			}
			if n == 0 {
				fail(w, http.StatusBadRequest, "the file is empty")
				return
			}
		}
	}
	if u.path == "" || u.Type == "" {
		fail(w, http.StatusBadRequest, "a device type and a file are required")
		return
	}
	u.parallel = min(max(u.parallel, 1), 16)
	if st, err := os.Stat(u.path); err == nil && st.Size() > int64(upgradeMax) {
		fail(w, http.StatusBadRequest, "the file is larger than 1 GiB, which is the most a device takes")
		return
	}
	// A file for another type of device is turned away here. The
	// devices would turn it away too, but only after all of it has been
	// sent to them.
	compatible, version := bundleManifest(u.path)
	if compatible != "" && compatible != u.Type {
		fail(w, http.StatusBadRequest, fmt.Sprintf("the file is software for %s, not for %s", compatible, u.Type))
		return
	}
	u.Version = version

	s.mu.Lock()
	for _, d := range s.proj().Devices() {
		p := s.probes[d.ID]
		if softwareType(p.info) != u.Type {
			continue
		}
		ud := &UpgradeDevice{ID: d.ID, Label: labelOf(d, p.info), State: "waiting", Canary: d.ID == canary}
		ud.From = p.info.Software.Version
		u.devs[d.ID] = d
		// The canary is listed first, it is the one to watch.
		if ud.Canary {
			u.Devices = append([]*UpgradeDevice{ud}, u.Devices...)
		} else {
			u.Devices = append(u.Devices, ud)
		}
	}
	s.mu.Unlock()
	if len(u.Devices) == 0 {
		fail(w, http.StatusBadRequest, "there are no devices of type "+u.Type)
		return
	}
	if canary != "" && !u.Devices[0].Canary {
		fail(w, http.StatusBadRequest, "the canary is not a device of type "+u.Type)
		return
	}
	tok := make([]byte, 16)
	rand.Read(tok)
	u.token = hex.EncodeToString(tok)
	if u.Devices[0].Canary {
		u.State = "canary"
	}

	s.mu.Lock()
	s.upgrade = u
	s.mu.Unlock()
	ok = true
	go s.runUpgrade(u)
	w.Header().Set("Content-Type", "application/json")
	w.Write(u.snapshot())
}

func (u *Upgrade) state() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.State
}

func (s *Server) runUpgrade(u *Upgrade) {
	ctx := context.Background()
	// The upgrade is not reported as over until the devices have been
	// read again, so the map shows what they run now.
	state, msg := "failed", ""
	finish := func(st, m string) { state, msg = st, m }
	defer func() {
		for _, ln := range u.serving {
			ln.Close()
		}
		os.Remove(u.path)
		s.ProbeAll(ctx)
		u.mu.Lock()
		u.State, u.Error = state, msg
		u.mu.Unlock()
		u.cancel()
	}()
	// cancelled ends an upgrade that was cancelled: what was installed
	// is taken out of the boot order again, and the devices that were
	// not reached are said to be skipped.
	cancelled := func(msg string) {
		var wg sync.WaitGroup
		for _, d := range u.Devices {
			switch d.State {
			case "installed":
				wg.Add(1)
				go func() {
					defer wg.Done()
					s.putBack(ctx, u, d)
				}()
			case "waiting":
				u.set(d, func() { d.State, d.Message = "skipped", "not touched, the upgrade was cancelled" })
			}
		}
		wg.Wait()
		finish("cancelled", msg)
	}

	rest := u.Devices
	if u.Devices[0].Canary {
		c := u.Devices[0]
		rest = u.Devices[1:]
		if s.installOn(ctx, u, c) && u.early.Err() == nil {
			s.restart(ctx, u, c)
		}
		if u.early.Err() != nil {
			if c.State == "done" {
				cancelled("The upgrade was cancelled. The canary " + c.Label + " had restarted and runs the new software. No other device was touched.")
			} else {
				cancelled("The upgrade was cancelled. No device was restarted.")
			}
			return
		}
		if c.State != "done" {
			for _, d := range rest {
				u.set(d, func() { d.State, d.Message = "skipped", "not touched, the canary failed" })
			}
			finish("failed", "The canary "+c.Label+" failed. No other device was touched.")
			return
		}
	}
	if len(rest) == 0 {
		finish("done", "")
		return
	}

	// Install on all first. That does not disturb traffic, and the
	// devices get the file while the network between them is whole.
	u.mu.Lock()
	u.State = "installing"
	u.mu.Unlock()
	var wg sync.WaitGroup
	slots := make(chan struct{}, u.parallel)
	for _, d := range rest {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			s.installOn(ctx, u, d)
		}()
	}
	wg.Wait()

	// Then restart them, all in one go to keep the outage short, but
	// in order: the ones furthest from this machine first. A device
	// that the others are reached through must not go down before
	// they have been told to restart, or they never are.
	//
	// From here the upgrade is not cancelled, and that is decided
	// under the lock a cancel is made under.
	u.mu.Lock()
	stop := u.early.Err() != nil
	if !stop {
		u.State = "restarting"
	}
	u.mu.Unlock()
	if stop {
		cancelled("The upgrade was cancelled. No device was restarted.")
		return
	}
	var pending []*pendingRestart
	var mu sync.Mutex
	for _, tier := range s.restartOrder(rest) {
		for _, d := range tier {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if p := s.requestRestart(ctx, u, d); p != nil {
					mu.Lock()
					pending = append(pending, p)
					mu.Unlock()
				}
			}()
		}
		// The next tier waits until this one has been told.
		wg.Wait()
	}
	for _, p := range pending {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.awaitRestart(ctx, u, p)
		}()
	}
	wg.Wait()

	failed := 0
	for _, d := range u.Devices {
		if d.State != "done" {
			failed++
		}
	}
	if failed > 0 {
		finish("failed", fmt.Sprintf("%d of %d devices were not upgraded.", failed, len(u.Devices)))
		return
	}
	finish("done", "")
}

// client is the way to a device. The device is held to the
// certificate it showed the first time, which is recorded here when
// this is that time.
func (s *Server) client(d project.Device) *restconf.Client {
	c := restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS)
	c.Pin(d.TLSCert, func(fp string) {
		if d.ID != "" {
			s.proj().SetTLSCert(d.ID, fp)
		}
	})
	return c
}

// readSoftware reads the software state, and keeps trying for a while
// when there is no answer. A device on a poor link drops off the
// network now and then, for longer than a few seconds, and that is no
// reason to give up on upgrading it. waiting is told about each miss.
func readSoftware(ctx context.Context, c *restconf.Client, waiting func(try int, err error)) (*device.Software, error) {
	start := time.Now()
	for try := 1; ; try++ {
		sw, err := device.ReadSoftware(ctx, c)
		if err == nil {
			if sw == nil {
				return nil, fmt.Errorf("the device reports no software state")
			}
			return sw, nil
		}
		if time.Since(start) > upgradeReach {
			return nil, fmt.Errorf("no answer in %v, %d tries: %w", upgradeReach, try, err)
		}
		if waiting != nil {
			waiting(try, err)
		}
		if !pause(ctx, upgradeRetryPause) {
			return nil, ctx.Err()
		}
	}
}

// transient reports whether a failed request is worth trying again:
// the device was not reached, or it answered that it cannot right now.
// An answer that says no is not.
func transient(err error) bool {
	var re *restconf.Error
	return !errors.As(err, &re) || re.Status >= 500 || re.Status == http.StatusTooManyRequests
}

// reason is the short end of a network error, without the URL that the
// user did not write and cannot do anything with.
func reason(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 && strings.Contains(msg, "://") {
		return msg[i+2:]
	}
	return msg
}

// origin is where this machine is on the map, when it is there: an
// unmanaged node that has one of this machine's addresses or its name.
// Origin overrides it.
func (s *Server) origin(g *topology.Graph) []string {
	if s.Origin != "" {
		return []string{s.Origin}
	}
	mine := map[string]bool{}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() {
				mine[ipn.IP.String()] = true
			}
		}
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	var out []string
	for _, n := range g.Nodes {
		if n.Managed {
			continue
		}
		name, _, _ := strings.Cut(n.Label, ".")
		if mine[strings.Trim(n.Address, "[]")] || (host != "" && strings.EqualFold(name, host)) {
			out = append(out, n.ID)
		}
	}
	return out
}

// distances is how many links each node on the map is from this
// machine. A node that is not connected to it there is left out, and
// so is every node when this machine is not on the map.
func (s *Server) distances() map[string]int {
	g := s.topology().Graph
	dist := map[string]int{}
	queue := s.origin(g)
	for _, id := range queue {
		dist[id] = 0
	}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for _, l := range g.Links {
			next := ""
			switch at {
			case l.A.Node:
				next = l.B.Node
			case l.B.Node:
				next = l.A.Node
			}
			if _, seen := dist[next]; next == "" || seen {
				continue
			}
			dist[next] = dist[at] + 1
			queue = append(queue, next)
		}
	}
	return dist
}

// restartOrder puts the devices in tiers by how many links they are
// from this machine, the furthest first. Devices in one tier can be
// restarted at the same time. When this machine is not on the map, or a
// device is not connected to it there, nothing is known about what is
// behind what, and those devices go in the first tier. A restart that
// then does not get through is asked for again, see awaitRestart.
func (s *Server) restartOrder(devs []*UpgradeDevice) [][]*UpgradeDevice {
	dist := s.distances()
	const unknown = 1 << 30
	by := map[int][]*UpgradeDevice{}
	var keys []int
	for _, d := range devs {
		if d.State != "installed" {
			continue
		}
		k, ok := dist[d.ID]
		if !ok {
			k = unknown
		}
		if by[k] == nil {
			keys = append(keys, k)
		}
		by[k] = append(by[k], d)
	}
	slices.Sort(keys)
	slices.Reverse(keys)
	var out [][]*UpgradeDevice
	for _, k := range keys {
		out = append(out, by[k])
	}
	return out
}

// errNoUpload is for a device with software from before it could be
// sent the file.
var errNoUpload = errors.New("the device does not take the file in a request")

// expectedOffset finds where the device wants the file to go on, in the
// error for a piece that was out of place. There is no field for it.
var expectedOffset = regexp.MustCompile(`Expected offset (\d+)`)

// upload sends the file to a device in pieces, each in a request of its
// own, for the device to install from. Nothing has to reach this
// machine from the device for it, so it works through NAT and past a
// firewall here.
//
// The device takes the pieces in order. A piece can have been stored
// though no answer came, and the next one sent is then out of place.
// The device refuses it and names the offset it expects, in the text of
// the error, and the file is sent on from there. The device drops what
// it has after five minutes without a piece. Then it names no offset,
// and the file is sent again from the start.
func (s *Server) upload(ctx context.Context, u *Upgrade, ud *UpgradeDevice, c *restconf.Client) error {
	f, err := os.Open(u.path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	buf := make([]byte, upgradePiece)
	again := 0
	progress := time.Now()
	var sent time.Time
	for off := int64(0); off < size; {
		if !pause(ctx, upgradePace-time.Since(sent)) {
			return ctx.Err()
		}
		sent = time.Now()
		n, err := f.ReadAt(buf, off)
		if n == 0 {
			return err
		}
		input := map[string]any{"infix-system:input": map[string]any{
			"offset": strconv.FormatInt(off, 10),
			"data":   buf[:n],
		}}
		err = c.RPC(ctx, "infix-system:upload-bundle", input, nil)
		if err == nil {
			off += int64(n)
			progress = time.Now()
			u.set(ud, func() { ud.Percent, ud.Message = int(off*100/size), "sending the file" })
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var re *restconf.Error
		answered := errors.As(err, &re)
		if answered && re.Status == http.StatusTooManyRequests {
			// Asked too fast, by this and whatever else asks the
			// device. The piece was not taken.
			if time.Since(progress) > upgradeReach {
				return err
			}
			pause(ctx, time.Second)
			continue
		}
		if answered && re.Status < 500 {
			// A device that does not know the request answers that
			// the request is wrong. One that knows it has no reason
			// to, for the first piece.
			if off == 0 && re.Status != http.StatusUnauthorized && re.Status != http.StatusForbidden {
				return errNoUpload
			}
			return err
		}
		if time.Since(progress) > upgradeReach {
			return err
		}
		if answered && re.Status == http.StatusInternalServerError && off > 0 {
			if again++; again > 10 {
				return fmt.Errorf("the device and the tool lost step %d times: %w", again, err)
			}
			// Sending it again does not make it smaller.
			if strings.Contains(re.Message, "too large") {
				return err
			}
			if m := expectedOffset.FindStringSubmatch(re.Message); m != nil {
				if want, e := strconv.ParseInt(m[1], 10, 64); e == nil && want != off && want <= size {
					off = want
					continue
				}
			}
			off = 0
			u.set(ud, func() { ud.Percent, ud.Message = 0, "sending the file again, the device no longer has it" })
			continue
		}
		u.set(ud, func() { ud.Message = fmt.Sprintf("no contact (%s), trying again", reason(err)) })
		pause(ctx, upgradeRetryPause)
	}
	return nil
}

// installOn gets the file to one device and has it write the file to
// its spare slot. It reports whether the device is ready to restart
// into it.
func (s *Server) installOn(ctx context.Context, u *Upgrade, ud *UpgradeDevice) bool {
	d := u.devs[ud.ID]
	c := s.client(d)
	c.SetTimeout(upgradeTimeout)
	failed := func(format string, a ...any) bool {
		u.set(ud, func() { ud.State, ud.Error = "failed", fmt.Sprintf(format, a...) })
		return false
	}
	// Until the device is told to install, a cancel stops here.
	skipped := func() bool {
		u.set(ud, func() {
			ud.State, ud.Percent, ud.Message = "skipped", 0, "nothing was installed, the upgrade was cancelled"
		})
		return false
	}
	if u.early.Err() != nil {
		return skipped()
	}
	u.set(ud, func() { ud.State, ud.Message = "installing", "starting" })

	waiting := func(try int, err error) {
		u.set(ud, func() { ud.Message = fmt.Sprintf("no contact (%s), trying again, try %d", reason(err), try+1) })
	}
	before, err := readSoftware(u.early, c, waiting)
	if u.early.Err() != nil {
		return skipped()
	}
	if err != nil {
		return failed("could not read the software state, nothing was installed: %v", err)
	}
	ud.order = before.BootOrder
	u.set(ud, func() { ud.Message = "starting" })
	// The file is sent to the device. One with older software cannot
	// take it that way, and fetches it from this machine instead.
	input := map[string]any{"infix-system:input": map[string]any{"uploaded": []any{nil}}}
	switch err := s.upload(u.early, u, ud, c); {
	case u.early.Err() != nil:
		return skipped()
	case errors.Is(err, errNoUpload):
		link, err := s.serve(u, d)
		if err != nil {
			return failed("%v", err)
		}
		input = map[string]any{"infix-system:input": map[string]string{"url": link}}
	case err != nil:
		return failed("could not send the file, nothing was installed: %v", err)
	}
	u.set(ud, func() { ud.Percent, ud.Message = 0, "starting" })
	for begun := time.Now(); ; {
		err := c.RPC(ctx, "infix-system:install-bundle", input, nil)
		if err == nil {
			break
		}
		if !transient(err) {
			return failed("the device refused the installation: %v", err)
		}
		// The request may have arrived though no answer did. Then
		// the device is installing, and asking again would only be
		// refused.
		if sw, e := device.ReadSoftware(ctx, c); e == nil && sw != nil &&
			sw.Installer.Operation != "" && sw.Installer.Operation != "idle" {
			break
		}
		if time.Since(begun) > upgradeReach {
			return failed("could not start the installation, nothing was installed: %v", err)
		}
		u.set(ud, func() { ud.Message = fmt.Sprintf("no contact (%s), trying again", reason(err)) })
		time.Sleep(upgradeRetryPause)
	}

	// The installer goes from idle to busy and back to idle. A quick
	// failure can be over between two polls, so a new error or a new
	// boot order also counts as having run.
	start := time.Now()
	started, ran := false, false
	var idle time.Time // when the installer was first seen to be done
	for {
		time.Sleep(upgradePoll)
		sw, err := device.ReadSoftware(ctx, c)
		if err != nil || sw == nil {
			// The state can be gone for a moment under load.
			if time.Since(start) > upgradeInstallTime {
				return failed("lost contact while installing: %v", err)
			}
			continue
		}
		in := sw.Installer
		busy := in.Operation != "" && in.Operation != "idle"
		changed := !slices.Equal(sw.BootOrder, before.BootOrder) && len(sw.BootOrder) > 0
		newError := in.LastError != "" && in.LastError != before.Installer.LastError
		started = started || busy || changed || newError
		ran = ran || busy
		u.set(ud, func() {
			if busy {
				ud.Percent, ud.Message = in.Percent, in.Message
			}
		})
		if busy {
			if time.Since(start) > upgradeInstallTime {
				return failed("still installing after %v", upgradeInstallTime)
			}
			continue
		}
		if !started {
			if time.Since(start) > upgradeStartLimit {
				if in.LastError != "" {
					return failed("%s", in.LastError)
				}
				return failed("the device never started installing")
			}
			continue
		}
		// The installer clears its last error when it starts, so an
		// error that is there after it has run is from this run.
		if in.LastError != "" {
			return failed("%s", in.LastError)
		}
		// The slot that was written is put first in the boot order.
		// It is there already when an earlier installation wrote it and
		// the device never restarted into it. The order then does not
		// change, and that the installer ran and ended without an error
		// is what there is to go on.
		spareFirst := len(sw.BootOrder) > 0 && sw.Booted != "" && sw.BootOrder[0] != sw.Booted
		if changed || (ran && spareFirst) {
			u.set(ud, func() { ud.State, ud.Percent, ud.Message = "installed", 100, "installed, waiting to restart" })
			return true
		}
		if strings.Contains(strings.ToLower(in.Message), "failed") {
			return failed("%s", in.Message)
		}
		// The boot order follows a moment after the installer. The
		// wait for it is counted from when the installer was done, not
		// from when it began, or a long installation would have used
		// it all up.
		if idle.IsZero() {
			idle = time.Now()
		}
		if time.Since(idle) > upgradeSettle {
			return failed("the installation ended but the boot order did not change")
		}
	}
}

// putBack makes a device that has installed the new software start the
// old one at its next restart, as before. The new software stays in the
// spare slot, where the next installation writes over it.
func (s *Server) putBack(ctx context.Context, u *Upgrade, ud *UpgradeDevice) {
	c := s.client(u.devs[ud.ID])
	c.SetTimeout(upgradeTimeout)
	input := map[string]any{"infix-system:input": map[string]any{"boot-order": ud.order}}
	var err error
	for begun := time.Now(); ; time.Sleep(upgradeRetryPause) {
		if err = c.RPC(ctx, "infix-system:set-boot-order", input, nil); err == nil || !transient(err) || time.Since(begun) > upgradeReach {
			break
		}
	}
	u.set(ud, func() {
		if err != nil {
			ud.State, ud.Error = "failed", fmt.Sprintf("the upgrade was cancelled, but the boot order could not be put back, so it starts the new software at its next restart: %v", err)
			return
		}
		ud.State, ud.Percent, ud.Message = "skipped", 0, "the upgrade was cancelled. The new software was installed, but the device starts the old one as before"
	})
}

// restart boots the device into what was installed and checks that it
// comes back running from the slot that is first in the boot order.
func (s *Server) restart(ctx context.Context, u *Upgrade, ud *UpgradeDevice) {
	if p := s.requestRestart(ctx, u, ud); p != nil {
		s.awaitRestart(ctx, u, p)
	}
}

// pendingRestart is a device that has been told to restart.
type pendingRestart struct {
	ud     *UpgradeDevice
	before *device.Software
	sent   time.Time
	// answered is whether the device acknowledged the request. A
	// device that is going down often does not, so this only says
	// when to be suspicious.
	answered bool
}

// requestRestart tells the device to restart. It returns nil when the
// device could not even be read first, and has then marked it failed.
func (s *Server) requestRestart(ctx context.Context, u *Upgrade, ud *UpgradeDevice) *pendingRestart {
	d := u.devs[ud.ID]
	c := s.client(d)
	c.SetTimeout(upgradeTimeout)
	before, err := readSoftware(ctx, c, func(try int, err error) {
		u.set(ud, func() {
			ud.Message = fmt.Sprintf("installed, no contact (%s), trying again, try %d", reason(err), try+1)
		})
	})
	if err != nil {
		u.set(ud, func() {
			ud.State, ud.Error = "failed", fmt.Sprintf("could not read the software state before the restart, it was not restarted: %v", err)
		})
		return nil
	}
	u.set(ud, func() { ud.State, ud.Message = "restarting", "restarting" })
	err = c.RPC(ctx, "ietf-system:system-restart", nil, nil)
	return &pendingRestart{ud: ud, before: before, sent: time.Now(), answered: err == nil}
}

// awaitRestart waits for the device to come back and checks what it
// runs. Whether it restarted shows in its boot time. A device that
// answers with the boot time it had is still on its old run: the
// request did not reach it, usually because something between it and
// this machine went down first. It is then asked again.
func (s *Server) awaitRestart(ctx context.Context, u *Upgrade, p *pendingRestart) {
	ud, before := p.ud, p.before
	d := u.devs[ud.ID]
	failed := func(format string, a ...any) {
		u.set(ud, func() { ud.State, ud.Error = "failed", fmt.Sprintf(format, a...) })
	}
	start := time.Now()
	down := false
	resent := 0
	for time.Since(start) < upgradeBootTime {
		time.Sleep(upgradePoll)
		// A new client each time. The old connection died with the
		// restart.
		c := s.client(d)
		sw, err := device.ReadSoftware(ctx, c)
		if err != nil || sw == nil {
			down = true
			continue
		}
		// The boot time tells a restart apart from a device that just
		// kept answering. Without one, having been away has to do.
		//
		// A device works its boot time out from its clock, so it can
		// move without a restart: by a second from rounding, or by any
		// amount when the clock is set. A restart takes much longer
		// than the time between two questions here, so a device that
		// never was away has not restarted, whatever its boot time
		// says. Its new boot time is then the one to compare with.
		same := sameBoot(before.BootTime, sw.BootTime)
		if !same && !down && sw.BootTime != "" {
			before.BootTime, same = sw.BootTime, true
		}
		if same && (sw.BootTime != "" || !down) {
			if sw.BootTime != "" && resent < 5 && (!p.answered || time.Since(p.sent) > upgradeResend) {
				resent++
				u.set(ud, func() { ud.Message = "restarting, asked again" })
				err := c.RPC(ctx, "ietf-system:system-restart", nil, nil)
				p.sent, p.answered = time.Now(), err == nil
			}
			continue
		}
		if len(sw.BootOrder) == 0 || sw.Booted == "" {
			continue // up, but the state is not filled in yet
		}
		if sw.Booted != sw.BootOrder[0] {
			failed("it came back running %s, not the new software in %s", sw.Booted, sw.BootOrder[0])
			return
		}
		u.set(ud, func() { ud.State, ud.Message, ud.To = "done", "", sw.Version })
		return
	}
	failed("it did not come back within %v after the restart", upgradeBootTime)
}

// sameBoot tells whether two boot times are of the same run of the
// device. They are when they are within a few seconds of each other,
// since the device rounds the value to whole seconds each time it is
// asked.
func sameBoot(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ta.Sub(tb).Abs() <= upgradeBootJitter
}

// serve makes the uploaded file available to a device that cannot be
// sent it, and returns the URL for it. The device fetches the file
// itself, so the file is served
// on the address of this machine that faces the device, on its own
// port, under a path that cannot be guessed. The UI stays on localhost.
func (s *Server) serve(u *Upgrade, d project.Device) (string, error) {
	local, err := s.LocalAddr(d.Address)
	if err != nil {
		return "", fmt.Errorf("cannot tell which address the device reaches this machine on: %w", err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	ln := u.serving[local]
	if ln == nil {
		ln, err = net.Listen("tcp", net.JoinHostPort(local, "0"))
		if err != nil {
			return "", fmt.Errorf("cannot serve the file on %s: %w", local, err)
		}
		u.serving[local] = ln
		path := "/" + u.token + "/" + url.PathEscape(u.File)
		mux := http.NewServeMux()
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, u.path)
		})
		go http.Serve(ln, mux)
	}
	return "http://" + ln.Addr().String() + "/" + u.token + "/" + url.PathEscape(u.File), nil
}

// localAddr is the address of this machine that is used to reach a
// device, which is then also where the device can reach this machine.
func localAddr(address string) (string, error) {
	conn, err := net.Dial("udp", net.JoinHostPort(hostPart(address), "9"))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
