package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/mattiaswal/koll/internal/server"
	"golang.org/x/term"
)

// yes asks a question that is answered with y or n, and goes on with
// the answer.
func (m *model) yes(question string, then func(bool)) {
	m.ask(question+" y/n", "", false, func(a string) {
		then(strings.HasPrefix(strings.ToLower(strings.TrimSpace(a)), "y"))
	})
}

// offer asks whether to try the login on the neighbors that are not
// managed. A neighbor says itself what it is called and where it is
// reached, and the login is sent there, so it is not done without a
// yes. Each neighbor is asked about once, and again when again is set,
// which is what the key does.
func (m *model) offer(again bool) {
	if m.offered == nil || again {
		m.offered = map[string]bool{}
	}
	var ids, names []string
	for _, n := range m.topo.Neighbors {
		if !m.offered[n.ID] {
			m.offered[n.ID] = true
			ids = append(ids, n.ID)
			names = append(names, fmt.Sprintf("%s at %s on %s", n.Label, n.Address, n.Via))
		}
	}
	if len(ids) == 0 {
		if again {
			m.note, m.noteBad = "There is no neighbor to try a login on.", false
		}
		return
	}
	m.yes(fmt.Sprintf("Send the login to %d %s that %s not managed: %s?", len(ids), plural(len(ids), "neighbor"),
		map[bool]string{true: "is", false: "are"}[len(ids) == 1], strings.Join(names, ", ")), func(ok bool) {
		if !ok {
			return
		}
		var out struct {
			Added    int  `json:"added"`
			Topology topo `json:"topology"`
		}
		m.do("Trying the login on the neighbors…", func() error {
			return m.c.call(m.ctx, "POST", "/api/neighbors", map[string]any{"nodes": ids}, &out)
		}, func(err error) {
			if err != nil {
				m.note, m.noteBad = err.Error(), true
				return
			}
			m.topo = out.Topology
			m.settle()
			m.note, m.noteBad = fmt.Sprintf("%d of %d took the login and %s added.", out.Added, len(ids), map[bool]string{true: "was", false: "were"}[out.Added == 1]), out.Added < len(ids)
			// Those behind the ones that were added.
			m.offer(false)
		})
	})
}

// find asks for some text and goes to the first device that has it in
// its name, address, model or MAC. Without text it goes to the next
// one that has what was last looked for.
func (m *model) find() {
	label := "Find a device"
	if m.found != "" {
		label += ", Enter for the next with " + m.found
	}
	m.ask(label, "", false, func(text string) {
		if text = strings.ToLower(strings.TrimSpace(text)); text == "" {
			text = m.found
		}
		if text == "" {
			return
		}
		m.found = text
		rows := build(&m.topo, tabDevices).rows
		start := 0
		if m.tab == tabDevices && m.open == "" {
			start = m.cur[tabDevices] + 1
		}
		for i := range rows {
			at := (start + i) % len(rows)
			n := m.topo.node(rows[at].id)
			if n == nil {
				continue
			}
			hay := n.Label + " " + n.Address + " " + strings.Join(n.Addresses, " ")
			if n.Info != nil {
				hay += " " + n.Info.Model + " " + n.Info.ChassisMAC + " " + n.Info.Serial
			}
			if strings.Contains(strings.ToLower(hay), text) {
				m.tab, m.open, m.sheet = tabDevices, "", nil
				m.cur[tabDevices] = at
				return
			}
		}
		m.note, m.noteBad = "No device has "+text+".", true
	})
}

func (m *model) say(format string, a ...any) { m.note, m.noteBad = fmt.Sprintf(format, a...), false }
func (m *model) fail(err error)              { m.note, m.noteBad = err.Error(), true }

// show lays something to read over the lists.
func (m *model) show(lines []line, leave func()) {
	m.closeSheet()
	m.sheet, m.leave = lines, leave
	if m.sheet == nil {
		m.sheet = []line{}
	}
}

func (m *model) closeSheet() {
	if m.leave != nil {
		m.leave()
	}
	m.sheet, m.leave, m.cancel = nil, nil, nil
}

// reload reads the topology the server has, after something that
// changed it without answering with it.
func (m *model) reload() {
	var t topo
	m.busy++
	go func() {
		err := m.c.call(m.ctx, "GET", "/api/topology", nil, &t)
		m.results <- func() {
			m.busy--
			if err == nil {
				m.topo = t
				m.settle()
			}
		}
	}()
}

// backup writes the startup config of every device to a zip in the
// directory the tool was started in.
func (m *model) backup() {
	var name string
	var devices, failed int
	m.do("Reading the startup config of every device…", func() error {
		req, err := http.NewRequestWithContext(m.ctx, "GET", m.c.base+"/api/backup", nil)
		if err != nil {
			return err
		}
		resp, err := m.c.hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			var e struct{ Error string }
			if json.Unmarshal(raw, &e) == nil && e.Error != "" {
				return fmt.Errorf("%s", e.Error)
			}
			return fmt.Errorf("%s", resp.Status)
		}
		name = "startup-config.zip"
		if f := regexp.MustCompile(`filename="([^"/]+)"`).FindStringSubmatch(resp.Header.Get("Content-Disposition")); f != nil {
			name = f[1]
		}
		fmt.Sscan(resp.Header.Get("X-Backup-Devices"), &devices)
		fmt.Sscan(resp.Header.Get("X-Backup-Failed"), &failed)
		// The configs have password hashes in them.
		return os.WriteFile(name, raw, 0o600)
	}, func(err error) {
		switch {
		case err != nil:
			m.fail(err)
		case failed > 0:
			m.note, m.noteBad = fmt.Sprintf("Backed up %d of %d devices to %s here. The failures are listed in backup.txt in the zip.", devices-failed, devices, name), true
		default:
			m.say("Backed up %d of %d devices to %s in this directory.", devices, devices, name)
		}
	})
}

// remove takes the open device out of the project.
func (m *model) remove() {
	id, label := m.open, m.topo.label(m.open)
	m.yes(fmt.Sprintf("Remove %s from the project? Nothing is changed on the device.", label), func(ok bool) {
		if !ok {
			return
		}
		m.open = ""
		m.fetch("Removing "+label+"…", "DELETE", "/api/devices/"+url.PathEscape(id), nil)
	})
}

// shelve puts the link alarm of the port under the cursor aside, or
// takes it back.
func (m *model) shelve(at line) {
	n := m.topo.node(m.open)
	if at.port == "" || at.addr != "" || n == nil || n.Info == nil {
		m.say("Put the cursor on a port in the list of ports to shelve its link alarm.")
		return
	}
	if !n.Info.HasAlarms {
		m.say("%s has no alarms to shelve.", n.Label)
		return
	}
	for _, p := range n.Info.Interfaces {
		if p.Name != at.port {
			continue
		}
		if p.Type != "ethernet" {
			m.say("%s is not an Ethernet port, it has no link alarm.", p.Name)
			return
		}
		what := "Shelving the link alarm of " + p.Name + "…"
		if p.Shelved {
			what = "Taking the link alarm of " + p.Name + " back…"
		}
		m.fetch(what, "POST", "/api/ports/shelve", map[string]any{"node": n.ID, "ports": []string{p.Name}, "shelve": !p.Shelved})
	}
}

// address adds an address to the port under the cursor, or removes the
// address under it. The device is asked what the change means first,
// and that is shown before anything is written.
func (m *model) address(at line, remove bool) {
	n := m.topo.node(m.open)
	if n == nil || at.port == "" {
		m.say("Put the cursor on a port to add an address to it, or on an address to remove it.")
		return
	}
	if remove {
		switch {
		case at.addr == "":
			m.say("Put the cursor on an address in the list of IP addresses to remove it.")
		case !at.removable:
			m.say("%s is not set in the config of %s, so there is nothing to remove.", at.addr, n.Label)
		default:
			m.planAddress(n.ID, at.port, at.addr, true)
		}
		return
	}
	m.ask(fmt.Sprintf("Address for %s on %s, as 10.0.0.5/24", at.port, n.Label), "", false, func(a string) {
		if a = strings.TrimSpace(a); a != "" {
			m.planAddress(n.ID, at.port, a, false)
		}
	})
}

func (m *model) planAddress(node, port, addr string, remove bool) {
	req := map[string]any{"node": node, "port": port, "address": addr, "remove": remove}
	var p server.AddressPlan
	m.do("Reading the device…", func() error { return m.c.call(m.ctx, "POST", "/api/address/plan", req, &p) }, func(err error) {
		m.note = ""
		if err == nil && p.Error != "" {
			err = fmt.Errorf("%s", p.Error)
		}
		if err != nil {
			m.fail(err)
			return
		}
		if len(p.Changes) == 0 {
			m.say("Nothing to change on %s.", p.Label)
			return
		}
		lines := []line{{text: "Change on " + p.Label, colour: head}}
		for _, c := range p.Changes {
			lines = append(lines, line{text: "  " + c})
		}
		for _, w := range p.Warnings {
			lines = append(lines, line{text: w, colour: warn})
		}
		m.show(lines, nil)
		question := "Apply?"
		if p.Dangerous {
			question = "This can cut the tool off from the device. Apply anyway?"
		}
		m.yes(question, func(ok bool) {
			if !ok {
				m.closeSheet()
				return
			}
			m.yes("Save to startup as well?", func(save bool) {
				m.closeSheet()
				req["save"], req["confirm"] = save, p.Dangerous
				var r struct {
					Applied, Saved bool
					SaveError      string
				}
				m.do("Writing to "+p.Label+"…", func() error { return m.c.call(m.ctx, "POST", "/api/address/apply", req, &r) }, func(err error) {
					switch {
					case err != nil:
						m.fail(err)
					case r.SaveError != "":
						m.note, m.noteBad = "Applied, but not saved to startup: "+r.SaveError, true
					case r.Saved:
						m.say("Applied on %s and saved to startup.", p.Label)
					default:
						m.say("Applied on %s.", p.Label)
					}
					m.reload()
				})
			})
		})
	})
}

// unused lists the ports that are on with a link alarm, and switches
// them off after a yes.
func (m *model) unused() {
	var list struct{ Devices []server.PortList }
	m.do("Reading every device…", func() error { return m.c.call(m.ctx, "POST", "/api/ports/unused", map[string]any{}, &list) }, func(err error) {
		m.note = ""
		if err != nil {
			m.fail(err)
			return
		}
		m.reload()
		ports, total := map[string][]string{}, 0
		lines := []line{{text: "Ports that are switched on and have a link alarm", colour: head}}
		var cells [][]string
		for _, d := range list.Devices {
			ports[d.ID] = d.Ports
			total += len(d.Ports)
			cells = append(cells, []string{d.Label, strings.Join(d.Ports, " ")})
		}
		if total == 0 {
			m.say("No port that is switched on has a link alarm. There is nothing to disable.")
			return
		}
		_, text := table([]string{"", ""}, cells)
		for _, s := range text {
			lines = append(lines, line{text: "  " + s})
		}
		lines = append(lines, line{}, line{text: "A switched off port stays dark when something is plugged in, until it is enabled again on the device. A port whose alarm is shelved is left on.", colour: dim})
		m.show(lines, nil)
		m.yes(fmt.Sprintf("Switch these %d %s off?", total, plural(total, "port")), func(ok bool) {
			if !ok {
				m.closeSheet()
				return
			}
			m.yes("Save to startup as well?", func(save bool) {
				var r struct{ Results []server.PortResult }
				m.do("Switching ports off…", func() error {
					return m.c.call(m.ctx, "POST", "/api/ports/disable", map[string]any{"ports": ports, "save": save}, &r)
				}, func(err error) {
					m.note = ""
					if err != nil {
						m.closeSheet()
						m.fail(err)
						return
					}
					out := []line{{text: "Unused ports", colour: head}}
					for _, d := range r.Results {
						switch {
						case d.Error != "":
							out = append(out, line{text: fmt.Sprintf("  %s: %s", d.Label, d.Error), colour: bad})
							continue
						case len(d.Disabled) > 0:
							s := fmt.Sprintf("  %s: switched off %s", d.Label, strings.Join(d.Disabled, " "))
							if d.Saved {
								s += ", saved to startup"
							}
							out = append(out, line{text: s})
						}
						if len(d.Skipped) > 0 {
							out = append(out, line{text: fmt.Sprintf("  %s: left on %s, no longer unused", d.Label, strings.Join(d.Skipped, " ")), colour: dim})
						}
						if d.SaveErr != "" {
							out = append(out, line{text: fmt.Sprintf("  %s: not saved to startup: %s", d.Label, d.SaveErr), colour: bad})
						}
					}
					m.show(out, nil)
					m.reload()
				})
			})
		})
	})
}

// upgradeOver says whether an upgrade is no longer running.
func upgradeOver(u *server.Upgrade) bool {
	return u.State == "done" || u.State == "failed" || u.State == "cancelled" || u.State == "idle"
}

// cancelUpgrade stops the upgrade that runs, after asking. What comes
// of it shows in the upgrade as it is followed.
func (m *model) cancelUpgrade() {
	m.yes("Cancel the upgrade? No device has restarted yet.", func(ok bool) {
		if !ok {
			return
		}
		m.do("Cancelling the upgrade…", func() error { return m.c.call(m.ctx, "POST", "/api/upgrade/cancel", nil, nil) }, func(err error) {
			if err != nil {
				m.fail(err)
				return
			}
			m.say("The upgrade is being cancelled.")
		})
	})
}

// cancellable sets whether the upgrade on the sheet can be cancelled:
// until the devices are restarted.
func (m *model) cancellable(u *server.Upgrade) {
	m.cancel = nil
	if !upgradeOver(u) && u.State != "restarting" {
		m.cancel = m.cancelUpgrade
	}
}

// upgradeLines is an upgrade as it stands, to read.
func upgradeLines(u *server.Upgrade) []line {
	file := u.File
	if u.Version != "" {
		file += " (" + u.Version + ")"
	}
	title := fmt.Sprintf("Upgrade of %s with %s: %s", u.Type, file, u.State)
	out := []line{{text: title, colour: head}}
	if u.Error != "" {
		out = append(out, line{text: u.Error, colour: bad})
	}
	var cells [][]string
	var colours []colour
	for _, d := range u.Devices {
		state, c := d.State, plain
		if d.Percent > 0 && d.State == "installing" {
			state = fmt.Sprintf("installing %d%%", d.Percent)
		}
		what := d.Message
		switch {
		case d.Error != "":
			what, c = d.Error, bad
		case d.State == "done":
			what, c = strings.TrimSpace(d.From+" to "+d.To), good
		case d.State == "waiting" || d.State == "skipped":
			c = dim
		}
		name := d.Label
		if d.Canary {
			name += " (canary)"
		}
		cells, colours = append(cells, []string{name, state, what}), append(colours, c)
	}
	h, text := table([]string{"Device", "State", ""}, cells)
	out = append(out, line{text: h, colour: dim})
	for i, s := range text {
		out = append(out, line{text: s, colour: colours[i]})
	}
	return out
}

// upgrade installs new software on all devices of one type, from a
// file on this machine. An upgrade that already runs is shown.
func (m *model) upgrade() {
	now := &server.Upgrade{}
	m.do("Asking for upgrades…", func() error { return m.c.call(m.ctx, "GET", "/api/upgrade", nil, now) }, func(err error) {
		m.note = ""
		if err != nil {
			m.fail(err)
			return
		}
		if !upgradeOver(now) {
			m.watchUpgrade(now)
			return
		}
		// Devices that take the same software, by what they take.
		types := map[string][]string{}
		ids := map[string]string{}
		for _, n := range m.topo.managed() {
			if n.Info != nil && n.Info.Software != nil && n.Info.Software.Compatible != "" {
				t := n.Info.Software.Compatible
				types[t] = append(types[t], n.Label)
				ids[t+"\x00"+n.Label] = n.ID
			}
		}
		var names []string
		for t := range types {
			names = append(names, t)
		}
		sort.Strings(names)
		if len(names) == 0 {
			m.say("No device says what software it takes, so there is nothing to upgrade.")
			return
		}
		m.ask(fmt.Sprintf("Upgrade. Type of device (%s)", strings.Join(names, ", ")), names[0], false, func(typ string) {
			typ = strings.TrimSpace(typ)
			devs := types[typ]
			if len(devs) == 0 {
				m.note, m.noteBad = "There are no devices of type "+typ+".", true
				return
			}
			m.ask("Software file on this machine", "", false, func(path string) {
				path = home(strings.TrimSpace(path))
				if st, err := os.Stat(path); err != nil || st.IsDir() {
					m.note, m.noteBad = "There is no file "+path+".", true
					return
				}
				m.ask(fmt.Sprintf("Canary, upgraded alone first (%s), empty for none", strings.Join(devs, ", ")), devs[0], false, func(canary string) {
					canary = strings.TrimSpace(canary)
					id := ids[typ+"\x00"+canary]
					if canary != "" && id == "" {
						m.note, m.noteBad = canary+" is not a device of type "+typ+".", true
						return
					}
					m.ask("Send the file to how many devices at a time, 1 to 16", "4", false, func(n string) {
						parallel, err := strconv.Atoi(strings.TrimSpace(n))
						if err != nil || parallel < 1 || parallel > 16 {
							m.note, m.noteBad = "That is not a number from 1 to 16.", true
							return
						}
						m.yes(fmt.Sprintf("Install %s on %d %s of type %s and restart them?", filepath.Base(path), len(devs), plural(len(devs), "device"), typ), func(ok bool) {
							if ok {
								m.startUpgrade(typ, path, id, parallel)
							}
						})
					})
				})
			})
			m.prompt.complete = completePath
		})
	})
}

// home writes out a path that starts in the home directory.
func home(path string) string {
	if dir, err := os.UserHomeDir(); err == nil && (path == "~" || strings.HasPrefix(path, "~/")) {
		return filepath.Join(dir, path[1:])
	}
	return path
}

// completePath fills in a path as far as it can only be one thing, the
// way a shell does on Tab. A directory gets its slash. When there is
// more than one way to go on, they are given too, to choose from.
// Files that begin with a dot are left out until a dot is typed.
func completePath(typed string) (string, []string) {
	dir, base := filepath.Split(typed)
	look := home(dir)
	if look == "" {
		look = "."
	}
	entries, err := os.ReadDir(look)
	if err != nil {
		return typed, nil
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, base) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".")) {
			continue
		}
		// A link to a directory is one to go into as well.
		if st, err := os.Stat(filepath.Join(look, name)); err == nil && st.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return typed, nil
	}
	common := names[0]
	for _, n := range names[1:] {
		for !strings.HasPrefix(n, common) {
			_, size := utf8.DecodeLastRuneInString(common)
			common = common[:len(common)-size]
		}
	}
	if len(names) == 1 {
		return dir + common, nil
	}
	return dir + common, names
}

func (m *model) startUpgrade(typ, path, canary string, parallel int) {
	st := &server.Upgrade{}
	m.do("Handing "+filepath.Base(path)+" to the server…", func() error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		// Written as it is read. The file can be larger than is
		// good to hold in memory.
		rd, wr := io.Pipe()
		form := multipart.NewWriter(wr)
		go func() {
			form.WriteField("type", typ)
			form.WriteField("canary", canary)
			form.WriteField("parallel", strconv.Itoa(parallel))
			part, err := form.CreateFormFile("file", filepath.Base(path))
			if err == nil {
				_, err = io.Copy(part, f)
			}
			if err == nil {
				err = form.Close()
			}
			wr.CloseWithError(err)
		}()
		req, err := http.NewRequestWithContext(m.ctx, "POST", m.c.base+"/api/upgrade", rd)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", form.FormDataContentType())
		resp, err := (&http.Client{Transport: m.c.hc.Transport}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			var e struct{ Error string }
			if json.Unmarshal(raw, &e) == nil && e.Error != "" {
				return fmt.Errorf("%s", e.Error)
			}
			return fmt.Errorf("%s", resp.Status)
		}
		return json.Unmarshal(raw, st)
	}, func(err error) {
		m.note = ""
		if err != nil {
			m.fail(err)
			return
		}
		m.watchUpgrade(st)
	})
}

// upgradePoll is how often a running upgrade is asked for.
var upgradePoll = time.Second

// watchUpgrade shows an upgrade and follows it until it is over or the
// user puts it away. It goes on in the server either way.
func (m *model) watchUpgrade(st *server.Upgrade) {
	ctx, stop := context.WithCancel(m.ctx)
	m.show(upgradeLines(st), stop)
	m.cancellable(st)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(upgradePoll):
			}
			now := &server.Upgrade{}
			if err := m.c.call(ctx, "GET", "/api/upgrade", nil, now); err != nil {
				continue
			}
			m.results <- func() {
				if ctx.Err() != nil {
					return // put away in the meantime
				}
				m.sheet = upgradeLines(now)
				m.cancellable(now)
				if upgradeOver(now) {
					if now.State == "done" {
						m.say("The upgrade is done.")
					} else if now.State == "cancelled" {
						m.say("The upgrade was cancelled.")
					} else {
						m.note, m.noteBad = "The upgrade failed.", true
					}
					m.reload()
				}
			}
			if upgradeOver(now) {
				return
			}
		}
	}()
}

// runConsole gives the terminal to a shell on a device, until the
// shell ends or Ctrl-] is pressed. The session is the server's, the
// same one the page shows, so the login and the host key are too.
func (m *model) runConsole(id string, fd int, typed <-chan []byte) {
	out := os.Stdout
	label := m.topo.label(id)
	fmt.Fprintf(out, "\x1b[0m\x1b[2J\x1b[H\x1b[?25hConsole on %s. It closes when you log out, or with Ctrl-].\r\n\r\n", label)
	done := func(format string, a ...any) {
		fmt.Fprintf(out, "\r\n"+format+" Press a key to go back.", a...)
		<-typed
	}
	w, h, _ := term.GetSize(int(os.Stdout.Fd()))
	ctx, stop := context.WithCancel(m.ctx)
	defer stop()
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("ws%s/api/console/%s?cols=%d&rows=%d", strings.TrimPrefix(m.c.base, "http"), url.PathEscape(id), w, h),
		&websocket.DialOptions{HTTPHeader: http.Header{server.KeyHeader: {m.c.key}}})
	if err != nil {
		done("Could not open a console: %v.", err)
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				out.Write(data)
			}
		}
	}()
	size := time.NewTicker(300 * time.Millisecond)
	defer size.Stop()
	for {
		select {
		case <-closed:
			done("")
			return
		case b, ok := <-typed:
			if !ok {
				return
			}
			if i := strings.IndexByte(string(b), 0x1d); i >= 0 { // Ctrl-]
				return
			}
			if ws.Write(ctx, websocket.MessageBinary, b) != nil {
				done("The console broke.")
				return
			}
		case <-size.C:
			if nw, nh, err := term.GetSize(int(os.Stdout.Fd())); err == nil && (nw != w || nh != h) {
				w, h = nw, nh
				ws.Write(ctx, websocket.MessageText, []byte(fmt.Sprintf(`{"cols":%d,"rows":%d}`, w, h)))
			}
		}
	}
}

// restoreWords is what the states of a restore are called.
var restoreWords = map[string]string{
	"differs": "differs from the backup", "same": "same as the backup", "missing": "not in the backup",
	"restored": "restored", "failed": "failed",
}

// postBackup sends a backup zip to the server, to compare with what
// the devices have in the datastore to or, with nodes, to write back to
// them there.
func (m *model) postBackup(path, to string, nodes []string) ([]server.RestoreResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", filepath.Base(path))
	part.Write(raw)
	form.WriteField("to", to)
	for _, n := range nodes {
		form.WriteField("apply", "1")
		form.WriteField("nodes", n)
	}
	form.Close()
	req, err := http.NewRequestWithContext(m.ctx, "POST", m.c.base+"/api/restore", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := m.c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Results []server.RestoreResult
		Error   string
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("%s", resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", out.Error)
	}
	return out.Results, nil
}

func restoreLines(title string, results []server.RestoreResult) []line {
	out := []line{{text: title, colour: head}}
	var cells [][]string
	var colours []colour
	for _, r := range results {
		what, c := restoreWords[r.Status], plain
		switch r.Status {
		case "failed":
			what, c = "failed: "+r.Error, bad
		case "restored":
			c = good
		case "same", "missing":
			c = dim
		}
		cells, colours = append(cells, []string{r.Label, what}), append(colours, c)
	}
	h, text := table([]string{"Device", ""}, cells)
	out = append(out, line{text: h, colour: dim})
	for i, s := range text {
		out = append(out, line{text: s, colour: colours[i]})
	}
	return out
}

// restore writes the config back from a backup zip on this machine, to
// running or to startup, on the devices that differ from it, after
// showing which those are and asking.
func (m *model) restore() {
	m.ask("Restore. Backup file", "", false, func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		m.ask("Restore to running or startup [running]", "", false, func(to string) {
			switch to = strings.ToLower(strings.TrimSpace(to)); {
			case strings.HasPrefix("running", to):
				to = "running"
			case strings.HasPrefix("startup", to):
				to = "startup"
			default:
				m.fail(fmt.Errorf("a backup is restored to running or to startup"))
				return
			}
			m.restoreTo(path, to)
		})
	})
	m.prompt.complete = completePath
}

func (m *model) restoreTo(path, to string) {
	var found []server.RestoreResult
	m.do("Comparing the backup with the devices…", func() (err error) {
		found, err = m.postBackup(path, to, nil)
		return err
	}, func(err error) {
		m.note = ""
		if err != nil {
			m.fail(err)
			return
		}
		var nodes []string
		for _, r := range found {
			if r.Status == "differs" {
				nodes = append(nodes, r.ID)
			}
		}
		m.show(restoreLines("Restore from "+filepath.Base(path), found), nil)
		if len(nodes) == 0 {
			m.say("No device differs from the backup, so there is nothing to restore.")
			return
		}
		when := "It takes effect at a restart."
		if to == "running" {
			when = "It takes effect at once."
		}
		m.yes(fmt.Sprintf("Write the config back to %s on the %d %s that %s? %s", to, len(nodes), plural(len(nodes), "device"), map[bool]string{true: "differs", false: "differ"}[len(nodes) == 1], when), func(ok bool) {
			if !ok {
				return
			}
			var done []server.RestoreResult
			m.do("Restoring…", func() (err error) {
				done, err = m.postBackup(path, to, nodes)
				return err
			}, func(err error) {
				m.note = ""
				if err != nil {
					m.fail(err)
					return
				}
				m.show(restoreLines("Restored from "+filepath.Base(path), done), nil)
				if to == "running" {
					m.say("Running was written. A restart undoes it until it is saved to startup.")
				} else {
					m.say("Only startup was written. The devices go on as they were until they restart.")
				}
				m.reload()
			})
		})
	})
}
