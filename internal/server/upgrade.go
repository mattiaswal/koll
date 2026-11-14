package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
)

// How long each stage of an upgrade may take. They are variables so the
// tests do not have to wait like a real device makes you wait.
var (
	upgradePoll        = 2 * time.Second
	upgradeStartLimit  = 2 * time.Minute  // from the request until the device shows it is installing
	upgradeInstallTime = 30 * time.Minute // download and write
	upgradeBootTime    = 10 * time.Minute // restart until it answers again
)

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
}

// Upgrade is one mass upgrade: a file, a type of device, and the
// devices of that type. With a canary, that device goes through the
// whole upgrade alone first, and the others are only touched if it
// comes back running the new software.
type Upgrade struct {
	// State is canary, installing, restarting, done or failed.
	State   string           `json:"state"`
	Type    string           `json:"type"`
	File    string           `json:"file"`
	Error   string           `json:"error,omitempty"`
	Devices []*UpgradeDevice `json:"devices"`

	mu      sync.Mutex
	path    string // the uploaded file
	token   string
	devs    map[string]project.Device
	serving map[string]net.Listener // by local address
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
	s.mu.Lock()
	busy := s.upgrade != nil && !slices.Contains([]string{"done", "failed"}, s.upgrade.state())
	s.mu.Unlock()
	if busy {
		fail(w, http.StatusConflict, "an upgrade is already running")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	u := &Upgrade{State: "installing", devs: map[string]project.Device{}, serving: map[string]net.Listener{}}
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

	s.mu.Lock()
	for _, d := range s.proj.Devices() {
		p := s.probes[d.ID]
		if softwareType(p.info) != u.Type {
			continue
		}
		ud := &UpgradeDevice{ID: d.ID, Label: d.Address, State: "waiting", Canary: d.ID == canary}
		if p.info.Hostname != "" {
			ud.Label = p.info.Hostname
		}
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
	}()

	rest := u.Devices
	if u.Devices[0].Canary {
		c := u.Devices[0]
		rest = u.Devices[1:]
		if s.installOn(ctx, u, c) {
			s.restart(ctx, u, c)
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
	// devices fetch the file while the network between them is whole.
	u.mu.Lock()
	u.State = "installing"
	u.mu.Unlock()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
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

	// Then restart them together, to keep the outage short.
	u.mu.Lock()
	u.State = "restarting"
	u.mu.Unlock()
	for _, d := range rest {
		if d.State != "installed" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.restart(ctx, u, d)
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

func (s *Server) client(d project.Device) *restconf.Client {
	return restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS)
}

// installOn has one device fetch the file and write it to its spare
// slot. It reports whether the device is ready to restart into it.
func (s *Server) installOn(ctx context.Context, u *Upgrade, ud *UpgradeDevice) bool {
	d := u.devs[ud.ID]
	c := s.client(d)
	failed := func(format string, a ...any) bool {
		u.set(ud, func() { ud.State, ud.Error = "failed", fmt.Sprintf(format, a...) })
		return false
	}
	u.set(ud, func() { ud.State, ud.Message = "installing", "starting" })

	before, err := device.ReadSoftware(ctx, c)
	if err != nil || before == nil {
		return failed("could not read the software state: %v", err)
	}
	link, err := s.serve(u, d)
	if err != nil {
		return failed("%v", err)
	}
	input := map[string]any{"infix-system:input": map[string]string{"url": link}}
	if err := c.RPC(ctx, "infix-system:install-bundle", input, nil); err != nil {
		return failed("the device refused the installation: %v", err)
	}

	// The installer goes from idle to busy and back to idle. A quick
	// failure can be over between two polls, so a new error or a new
	// boot order also counts as having run.
	start := time.Now()
	started := false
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
		if in.LastError != "" && (newError || !changed) {
			return failed("%s", in.LastError)
		}
		if strings.Contains(strings.ToLower(in.Message), "failed") && !changed {
			return failed("%s", in.Message)
		}
		if !changed {
			// The boot order follows a moment after the installer.
			if time.Since(start) > upgradeStartLimit {
				return failed("the installation ended but the boot order did not change")
			}
			continue
		}
		u.set(ud, func() { ud.State, ud.Percent, ud.Message = "installed", 100, "installed, waiting to restart" })
		return true
	}
}

// restart boots the device into what was installed and checks that it
// comes back running from the slot that is first in the boot order.
func (s *Server) restart(ctx context.Context, u *Upgrade, ud *UpgradeDevice) {
	d := u.devs[ud.ID]
	c := s.client(d)
	failed := func(format string, a ...any) {
		u.set(ud, func() { ud.State, ud.Error = "failed", fmt.Sprintf(format, a...) })
	}
	before, err := device.ReadSoftware(ctx, c)
	if err != nil || before == nil {
		failed("could not read the software state before the restart: %v", err)
		return
	}
	u.set(ud, func() { ud.State, ud.Message = "restarting", "restarting" })
	// The answer to this request may never come, the device is going
	// down. Whether it restarted shows in its boot time.
	c.RPC(ctx, "ietf-system:system-restart", nil, nil)

	start := time.Now()
	down := false
	for time.Since(start) < upgradeBootTime {
		time.Sleep(upgradePoll)
		// A new client each time. The old connection died with the
		// restart.
		sw, err := device.ReadSoftware(ctx, s.client(d))
		if err != nil || sw == nil {
			down = true
			continue
		}
		// The boot time tells a restart apart from a device that just
		// kept answering. Without one, having been away has to do.
		if sw.BootTime == before.BootTime && (sw.BootTime != "" || !down) {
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

// serve makes the uploaded file available to a device and returns the
// URL for it. The device fetches the file itself, so the file is served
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
	host := address
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	conn, err := net.Dial("udp", net.JoinHostPort(strings.Trim(host, "[]"), "9"))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
