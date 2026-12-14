// Package tui is the tool in a terminal, for where there is no
// desktop to show the page on: over SSH, or on a console.
//
// It is another face on the same server as the page has, and talks to
// it the same way, over HTTP. So it shows what the page shows, and
// what is done in one is seen in the other. It has the lists and the
// everyday things: log in, add a device, read again, save to startup.
// What needs the map to point at, as a VLAN between two ports, is
// done on the page.
//
// The screen is drawn with plain escape sequences, the ones every
// terminal since the VT100 takes. Curses itself would bring a C
// library into a tool that is otherwise one static binary.
package tui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/mattiaswal/koll/internal/server"
)

// client is the server, as the page sees it.
type client struct {
	base string
	// key is what the server wants with every request, see
	// server.RequireKey. shown is the address for a browser, with it.
	key   string
	shown string
	hc    *http.Client
}

// withKey puts the key on every request.
type withKey struct {
	key  string
	next http.RoundTripper
}

func (t withKey) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.key != "" {
		r = r.Clone(r.Context())
		r.Header.Set(server.KeyHeader, t.key)
	}
	return t.next.RoundTrip(r)
}

func (c *client) call(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s", e.Error)
		}
		return fmt.Errorf("%s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// events tells each time the server has something new, until ctx ends.
// The stream is opened again when it breaks.
func (c *client) events(ctx context.Context, news func()) {
	for ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, "GET", c.base+"/api/events", nil)
		resp, err := (&http.Client{Transport: c.hc.Transport}).Do(req) // no timeout, it is meant to stay open
		if err == nil {
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if strings.HasPrefix(sc.Text(), "data:") {
					news()
				}
			}
			resp.Body.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// What a key press comes to.
type key struct {
	r    rune // a character, zero for the named ones below
	name string
}

// input reads the terminal and sends what comes, as it comes. It is
// made into keys where the screen is drawn, and goes as it is to a
// device while the console is open.
func input(in io.Reader, out chan<- []byte) {
	for {
		buf := make([]byte, 256)
		n, err := in.Read(buf)
		if err != nil {
			close(out)
			return
		}
		out <- buf[:n]
	}
}

// An arrow and its like come as one read. Escape alone is the key
// itself.
var named = map[string]string{
	"\x1b[A": "up", "\x1b[B": "down", "\x1b[C": "right", "\x1b[D": "left",
	"\x1bOA": "up", "\x1bOB": "down", "\x1bOC": "right", "\x1bOD": "left",
	"\x1b[5~": "pgup", "\x1b[6~": "pgdn", "\x1b[H": "home", "\x1b[F": "end",
	"\x1b[1~": "home", "\x1b[4~": "end", "\x1bOH": "home", "\x1bOF": "end",
}

// parse makes keys of what was read from the terminal.
func parse(b []byte) []key {
	var out []key
	for len(b) > 0 {
		if b[0] == 0x1b {
			found := false
			for seq, name := range named {
				if bytes.HasPrefix(b, []byte(seq)) {
					out = append(out, key{name: name})
					b, found = b[len(seq):], true
					break
				}
			}
			if !found {
				if len(b) > 1 && (b[1] == '[' || b[1] == 'O') {
					// A key this tool has no use for. Its rest is
					// not characters.
					return out
				}
				// The key itself, with whatever was typed right
				// after it.
				out = append(out, key{name: "esc"})
				b = b[1:]
			}
			continue
		}
		r, size := utf8.DecodeRune(b)
		b = b[size:]
		switch r {
		case '\r', '\n':
			out = append(out, key{name: "enter"})
		case '\t':
			out = append(out, key{name: "tab"})
		case 0x7f, 0x08:
			out = append(out, key{name: "backspace"})
		case 0x03:
			out = append(out, key{name: "quit"}) // Ctrl-C, which raw mode does not turn into a signal
		default:
			if r >= 0x20 && r != utf8.RuneError {
				out = append(out, key{r: r})
			}
		}
	}
	return out
}

// prompt is a question on the bottom line.
type prompt struct {
	label  string
	value  []rune
	secret bool
	done   func(string)
	// complete is set where Tab fills in what is typed. It gives what
	// to have typed, and what there is to pick from when that is more
	// than one thing.
	complete func(string) (string, []string)
}

type model struct {
	c   *client
	ctx context.Context

	topo topo
	// offered is the neighbors the user has been asked about, see
	// offer.
	offered map[string]bool
	tab     int
	cur     [tabs]int // the row the cursor is on, per list
	open    string    // the device that is open, empty for the lists
	dcur    int       // the row the cursor is on in the open device
	// dport and daddr are the port and the address of that row, to
	// find it again when rows come and go above it.
	dport, daddr string

	// sheet is something to read that lies over the lists: a plan, how
	// a change went, an upgrade as it goes. Nil for none.
	sheet []line
	// leave is called when the sheet is put away.
	leave func()
	// cancel is set while the sheet is an upgrade that can still be
	// cancelled, and asks for that.
	cancel func()
	// console is the device a console is asked for on. The loop that
	// draws the screen opens it, since it takes the whole terminal.
	console string

	note    string // what the tool last had to say
	noteBad bool
	busy    int
	prompt  *prompt
	asked   bool // the login was asked for once by itself
	opened  bool // and so was the project password
	// choosing is set while the projects to pick from are read.
	choosing bool
	found    string // what was last looked for with /

	w, h int
	// results come here from what runs beside the screen.
	results chan func()
}

func newModel(ctx context.Context, url string) *model {
	base, key, _ := strings.Cut(url, "/#key=")
	m := &model{
		c: &client{base: base, key: key, shown: url, hc: &http.Client{
			Timeout:   3 * time.Minute,
			Transport: withKey{key, http.DefaultTransport},
		}},
		ctx:     ctx,
		results: make(chan func(), 16),
	}
	m.topo.init()
	return m
}

// do runs something that takes time beside the screen, and then fn
// with how it went, back where the screen is drawn.
func (m *model) do(what string, work func() error, then func(error)) {
	m.busy++
	m.note, m.noteBad = what, false
	go func() {
		err := work()
		m.results <- func() {
			m.busy--
			if then != nil {
				then(err)
				return
			}
			if err != nil {
				m.note, m.noteBad = err.Error(), true
			} else if m.busy == 0 {
				m.note = ""
			}
		}
	}()
}

// fetch runs a call that answers with the topology, and shows it.
func (m *model) fetch(what, method, path string, body any) {
	var t topo
	m.do(what, func() error { return m.c.call(m.ctx, method, path, body, &t) }, func(err error) {
		if err != nil {
			m.note, m.noteBad = err.Error(), true
			return
		}
		m.topo = t
		if m.busy == 0 {
			m.note = ""
		}
		m.settle()
	})
}

// settle keeps the cursors on rows that are there, after the lists
// have changed under them.
func (m *model) settle() {
	for tab := range m.cur {
		n := len(build(&m.topo, tab).rows)
		m.cur[tab] = max(0, min(m.cur[tab], n-1))
	}
	// The cursor in an open device stays on the port it was on. An
	// alarm that goes away, or an address that comes, moves the rows.
	if m.open != "" && m.dport != "" {
		all := detail(&m.topo, m.open)
		found := false
		for i, l := range all {
			if l.port == m.dport && l.addr == m.daddr {
				m.dcur, found = i, true
				break
			}
		}
		if !found {
			// The address is gone. Its port is still there.
			for i, l := range all {
				if l.port == m.dport && l.addr == "" {
					m.dcur, m.daddr = i, ""
					break
				}
			}
		}
	}
	// Which project comes before anything else, and is asked for
	// until there is one.
	if m.topo.Project.Choose {
		if m.prompt == nil && !m.choosing {
			m.choose()
		}
		return
	}
	// The project password comes next. It opens the logins that are
	// saved, and what is left to ask for is the devices without one.
	if m.topo.Project.Sealed && !m.opened && m.prompt == nil {
		m.opened = true
		m.unlock()
		return
	}
	// A tool that has just started knows the devices but not the
	// login. Ask once without being asked, as the page does.
	if len(m.topo.Locked) > 0 && !m.asked && m.prompt == nil {
		m.asked = true
		m.login()
	}
}

// choose asks which project to open, among the ones there are. Tab
// fills in a name. A name that is not there makes a new project.
func (m *model) choose() {
	var list struct {
		Projects []server.ProjectFile `json:"projects"`
	}
	m.choosing = true
	m.do("Reading the projects…", func() error {
		return m.c.call(m.ctx, "GET", "/api/projects", nil, &list)
	}, func(err error) {
		m.choosing = false
		if err != nil {
			m.note, m.noteBad = err.Error(), true
			return
		}
		var names, shown []string
		for _, p := range list.Projects {
			what := fmt.Sprintf("%d %s", p.Devices, plural(p.Devices, "device"))
			if p.Protected {
				what += ", password"
			}
			names, shown = append(names, p.Name), append(shown, fmt.Sprintf("%s (%s)", p.Name, what))
		}
		m.note, m.noteBad = "Projects: "+strings.Join(shown, "  "), false
		label := "Project to open, or a name for a new one"
		if len(names) == 0 {
			m.note, label = "There are no projects yet.", "A name for the first project"
		}
		open := func(name string, create bool) {
			m.fetch("Opening "+name+"…", "POST", "/api/project/open", map[string]any{"name": name, "create": create})
		}
		m.ask(label, "", false, func(name string) {
			name = strings.TrimSpace(name)
			switch {
			case name == "":
				m.settle()
			case slices.Contains(names, name):
				open(name, false)
			default:
				m.yes("There is no project called "+name+". Make it?", func(ok bool) {
					if ok {
						open(name, true)
					} else {
						m.settle()
					}
				})
			}
		})
		m.prompt.complete = func(typed string) (string, []string) {
			var among []string
			for _, n := range names {
				if strings.HasPrefix(n, typed) {
					among = append(among, n)
				}
			}
			if len(among) == 0 {
				return typed, nil
			}
			common := among[0]
			for _, n := range among[1:] {
				for !strings.HasPrefix(n, common) {
					common = common[:len(common)-1]
				}
			}
			if len(among) == 1 {
				return common, nil
			}
			return common, among
		}
	})
}

func (m *model) ask(label, value string, secret bool, done func(string)) {
	m.prompt = &prompt{label: label, value: []rune(value), secret: secret, done: done}
}

// unlock asks for the project password and opens the saved logins with
// it. Without an answer the logins are asked for as when there is no
// project password.
func (m *model) unlock() {
	m.ask("Project password, or Enter to log in by hand", "", true, func(pass string) {
		if pass == "" {
			m.settle()
			return
		}
		var t topo
		m.do("Opening the project…", func() error {
			return m.c.call(m.ctx, "POST", "/api/project/unlock", map[string]string{"password": pass}, &t)
		}, func(err error) {
			if err != nil {
				m.note, m.noteBad = err.Error()+". Press P to try again.", true
				return
			}
			m.topo = t
			m.note, m.noteBad = "The project is open. Reading the devices…", false
			m.settle()
		})
	})
}

// password opens a project that is sealed, and else gives it a
// password, another one, or none.
func (m *model) password() {
	p := m.topo.Project
	if p.Name == "" {
		m.note, m.noteBad = "This project is not kept in a file, so there is nowhere to save logins.", true
		return
	}
	if p.Sealed {
		m.unlock()
		return
	}
	label := "New project password, to save the logins in the project file"
	if p.Protected {
		label = "New project password, or none to stop saving the logins"
	}
	set := func(pass, done string) {
		var t topo
		m.do("Saving…", func() error {
			return m.c.call(m.ctx, "POST", "/api/project/password", map[string]string{"password": pass}, &t)
		}, func(err error) {
			if err != nil {
				m.note, m.noteBad = err.Error(), true
				return
			}
			m.topo = t
			m.note, m.noteBad = done, false
			m.settle()
		})
	}
	m.ask(label, "", true, func(pass string) {
		if pass == "" {
			if p.Protected {
				m.yes("Remove the project password? The logins are then asked for at every start.", func(ok bool) {
					if ok {
						set("", "The logins are no longer saved.")
					}
				})
			}
			return
		}
		m.ask("Once more", "", true, func(again string) {
			if again != pass {
				m.note, m.noteBad = "The two are not the same.", true
				return
			}
			set(pass, "The logins are saved in the project file.")
		})
	})
}

func (m *model) login() {
	if len(m.topo.Locked) == 0 {
		m.note, m.noteBad = "Every device is logged in to.", false
		return
	}
	n := len(m.topo.Locked)
	m.ask(fmt.Sprintf("Log in to %d %s. User", n, plural(n, "device")), "admin", false, func(user string) {
		m.ask("Password for "+user, "", true, func(pass string) {
			before := len(m.topo.Locked)
			var t topo
			m.do("Logging in…", func() error {
				return m.c.call(m.ctx, "POST", "/api/login", map[string]string{"username": user, "password": pass}, &t)
			}, func(err error) {
				if err != nil {
					m.note, m.noteBad = err.Error(), true
					return
				}
				m.topo = t
				m.settle()
				switch left := len(t.Locked); {
				case left == 0:
					m.note, m.noteBad = "Logged in.", false
				case left == before:
					m.note, m.noteBad = "No device took that login. Press l to try another.", true
				default:
					m.note, m.noteBad = fmt.Sprintf("%d %s did not take that login. Press l to try another for them.", left, plural(left, "device")), true
				}
				m.offer(false)
			})
		})
	})
}

func (m *model) add() {
	m.ask("Add a device. Address, host[:port]", "", false, func(addr string) {
		if strings.TrimSpace(addr) == "" {
			return
		}
		m.ask("User on "+addr, "admin", false, func(user string) {
			m.ask("Password for "+user, "", true, func(pass string) {
				var t topo
				m.do("Adding "+addr+"…", func() error {
					return m.c.call(m.ctx, "POST", "/api/devices", map[string]string{"address": addr, "username": user, "password": pass}, &t)
				}, func(err error) {
					if err != nil {
						m.note, m.noteBad = err.Error(), true
						return
					}
					m.topo, m.note = t, ""
					m.settle()
					m.offer(false)
				})
			})
		})
	})
}

// save copies running to startup, on the open device or on every
// device where they differ, after a yes.
func (m *model) save() {
	var ids, names []string
	for _, n := range m.topo.managed() {
		if n.Info != nil && n.Info.Config == "unsaved" && (m.open == "" || m.open == n.ID) {
			ids, names = append(ids, n.ID), append(names, n.Label)
		}
	}
	if len(ids) == 0 {
		m.note, m.noteBad = "Nothing to save, the running config is in startup.", false
		return
	}
	m.ask(fmt.Sprintf("Save the running config to startup on %s? y/n", strings.Join(names, ", ")), "", false, func(yes string) {
		if !strings.HasPrefix(strings.ToLower(yes), "y") {
			return
		}
		var r struct {
			Results  []server.SaveResult
			Topology topo
		}
		m.do("Saving…", func() error {
			return m.c.call(m.ctx, "POST", "/api/save", map[string]any{"nodes": ids}, &r)
		}, func(err error) {
			if err != nil {
				m.note, m.noteBad = err.Error(), true
				return
			}
			m.topo = r.Topology
			m.settle()
			var failed []string
			for _, x := range r.Results {
				if x.Error != "" {
					failed = append(failed, fmt.Sprintf("%s (%s)", x.Label, x.Error))
				}
			}
			if len(failed) > 0 {
				m.note, m.noteBad = "Not saved on "+strings.Join(failed, ", "), true
			} else {
				m.note, m.noteBad = fmt.Sprintf("Saved on %d %s.", len(r.Results), plural(len(r.Results), "device")), false
			}
		})
	})
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// rows is how many lines there are for a list or a device, between
// the two lines at the top and the two at the bottom.
func (m *model) rows() int { return max(m.h-5, 1) }

// press acts on a key. It says false when the tool is to stop.
func (m *model) press(k key) bool {
	if p := m.prompt; p != nil {
		switch {
		case k.name == "quit":
			return false
		case k.name == "esc":
			m.prompt = nil
		case k.name == "enter":
			m.prompt = nil
			p.done(string(p.value))
		case k.name == "tab" && p.complete != nil:
			value, among := p.complete(string(p.value))
			p.value = []rune(value)
			m.note, m.noteBad = strings.Join(among, "  "), false
		case k.name == "backspace":
			if len(p.value) > 0 {
				p.value = p.value[:len(p.value)-1]
			}
		case k.r != 0:
			p.value = append(p.value, k.r)
		}
		return true
	}
	if k.name == "quit" {
		return false
	}
	if m.sheet != nil {
		// Read, and put away.
		if k.name == "esc" || k.name == "enter" || k.name == "backspace" || k.r == 'q' {
			m.closeSheet()
		}
		if k.r == 'c' && m.cancel != nil {
			m.cancel()
		}
		return true
	}
	if k.r == 'q' {
		return false
	}
	// The same everywhere.
	switch k.r {
	case 'r':
		m.fetch("Reading every device…", "POST", "/api/refresh", nil)
		return true
	case 'l':
		m.login()
		return true
	case 'P':
		m.password()
		return true
	case '/':
		m.find()
		return true
	case 'a':
		m.add()
		return true
	case 'n':
		m.offer(true)
		return true
	case 's':
		m.save()
		return true
	case 'b':
		m.backup()
		return true
	case 'R':
		m.restore()
		return true
	case 'u':
		m.upgrade()
		return true
	case 'p':
		m.unused()
		return true
	}
	// A list is picked by its number from anywhere.
	if k.r >= '1' && k.r < '1'+tabs {
		m.tab, m.open = int(k.r-'1'), ""
		return true
	}
	page := m.rows()
	if m.open != "" {
		all := detail(&m.topo, m.open)
		var at line
		if m.dcur < len(all) {
			at = all[m.dcur]
		}
		switch {
		case k.name == "esc" || k.name == "left" || k.name == "backspace" || k.r == 'h':
			m.open = ""
		case k.name == "up" || k.r == 'k':
			m.dcur--
		case k.name == "down" || k.r == 'j':
			m.dcur++
		case k.name == "pgup":
			m.dcur -= page
		case k.name == "pgdn" || k.r == ' ':
			m.dcur += page
		case k.name == "home":
			m.dcur = 0
		case k.name == "end":
			m.dcur = len(all) - 1
		case k.r == 'c':
			m.console = m.open
		case k.r == 'd':
			m.remove()
		case k.r == 'x':
			m.shelve(at)
		case k.r == 'i':
			m.address(at, false)
		case k.r == '-':
			m.address(at, true)
		}
		m.dcur = max(0, min(m.dcur, len(all)-1))
		m.dport, m.daddr = "", ""
		if m.dcur < len(all) {
			m.dport, m.daddr = all[m.dcur].port, all[m.dcur].addr
		}
		return true
	}
	n := len(build(&m.topo, m.tab).rows)
	cur := &m.cur[m.tab]
	switch {
	case k.name == "tab" || k.name == "right":
		m.tab = (m.tab + 1) % tabs
	case k.name == "left":
		m.tab = (m.tab + tabs - 1) % tabs
	case k.name == "up" || k.r == 'k':
		*cur--
	case k.name == "down" || k.r == 'j':
		*cur++
	case k.name == "pgup":
		*cur -= page
	case k.name == "pgdn" || k.r == ' ':
		*cur += page
	case k.name == "home":
		*cur = 0
	case k.name == "end":
		*cur = n - 1
	case k.name == "enter":
		if rows := build(&m.topo, m.tab).rows; *cur < len(rows) && rows[*cur].id != "" {
			m.open, m.dcur = rows[*cur].id, 0
		}
	}
	if k.name != "tab" && k.name != "left" && k.name != "right" && k.r == 0 || k.r == 'j' || k.r == 'k' || k.r == ' ' {
		*cur = max(0, min(*cur, n-1))
	}
	return true
}

// screen is what to show, a line of text and its colour for every row
// of the terminal, and where the cursor of a prompt is.
type screen struct {
	lines  []line
	marked int // the row under the cursor, -1 for none
	curX   int // the column a prompt is typed at, -1 for none
}

func (m *model) view() screen {
	s := screen{marked: -1, curX: -1}
	put := func(c colour, text string) { s.lines = append(s.lines, line{text: text, colour: c}) }

	// The top: the lists to pick from, and how the network is.
	var top strings.Builder
	top.WriteString("Koll  ")
	// The project that is open, as on the page.
	if p := m.topo.Project; p.Name != "" {
		top.WriteString(p.Name)
		if p.Sealed {
			top.WriteString(" (locked)")
		}
		top.WriteString("  ")
	}
	for i, name := range tabNames {
		if i == m.tab && m.open == "" {
			fmt.Fprintf(&top, " [%d %s] ", i+1, name)
		} else {
			fmt.Fprintf(&top, "  %d %s  ", i+1, name)
		}
	}
	// Where the page is, for what is done there.
	if m.c != nil && utf8.RuneCountInString(top.String())+len(m.c.shown)+2 <= m.w {
		top.WriteString(strings.Repeat(" ", m.w-utf8.RuneCountInString(top.String())-len(m.c.shown)))
		top.WriteString(m.c.shown)
	}
	put(head, top.String())
	sum, c := summary(&m.topo)
	put(c, sum)

	page := m.rows()
	if m.sheet != nil {
		put(dim, "")
		for i := max(0, len(m.sheet)-page); i < len(m.sheet); i++ {
			s.lines = append(s.lines, m.sheet[i])
		}
	} else if m.open != "" {
		put(dim, "")
		all := detail(&m.topo, m.open)
		from := max(0, min(m.dcur-page/2, len(all)-page))
		for i := from; i < len(all) && i < from+page; i++ {
			if i == m.dcur {
				s.marked = len(s.lines)
			}
			s.lines = append(s.lines, all[i])
		}
	} else {
		l := build(&m.topo, m.tab)
		put(dim, l.head)
		if len(l.rows) == 0 {
			put(dim, map[int]string{
				tabDevices: "No devices yet. Press a to add one by its address. Its neighbors are followed to the rest.",
				tabLinks:   "No links.",
				tabAlarms:  "No alarms.",
				tabNets:    "No IP networks.",
			}[m.tab])
		}
		// The cursor is kept in what shows.
		from := max(0, min(m.cur[m.tab]-page/2, len(l.rows)-page))
		for i := from; i < len(l.rows) && i < from+page; i++ {
			if i == m.cur[m.tab] {
				s.marked = len(s.lines)
			}
			s.lines = append(s.lines, l.rows[i])
		}
	}
	for len(s.lines) < m.h-2 {
		put(plain, "")
	}
	s.lines = s.lines[:max(m.h-2, 0)]

	// The bottom: what the tool has to say, then what it asks, or
	// what can be pressed.
	if m.noteBad {
		put(bad, m.note)
	} else {
		put(plain, m.note)
	}
	switch {
	case m.prompt != nil:
		shown := string(m.prompt.value)
		if m.prompt.secret {
			shown = strings.Repeat("*", len(m.prompt.value))
		}
		text := m.prompt.label + ": " + shown
		put(head, text)
		s.curX = min(utf8.RuneCountInString(text), max(m.w-1, 0))
	case m.sheet != nil && m.cancel != nil:
		put(dim, "Esc put away  c cancel the upgrade")
	case m.sheet != nil:
		put(dim, "Esc put away")
	case m.open != "":
		put(dim, "Esc back  c console  s save  d remove  port: x shelve  i address  - remove address")
	default:
		put(dim, "Enter open  r read  a add  n neighbors  / find  l log in  P project  s save  p ports  u upgrade  b backup  R restore  q quit")
	}
	return s
}

// paint writes a screen to the terminal, whole. A terminal takes that
// faster than the eye sees, and nothing has to be kept of what was
// there before.
func paint(out io.Writer, s screen, w int, colours bool) {
	codes := map[colour]string{dim: "2", good: "32", warn: "33", bad: "31", head: "1"}
	var b bytes.Buffer
	b.WriteString("\x1b[?25l\x1b[H")
	for i, l := range s.lines {
		attr := ""
		if colours {
			attr = codes[l.colour]
		} else if l.colour == head {
			attr = "1"
		}
		if i == s.marked {
			attr = strings.TrimPrefix(attr+";7", ";")
		}
		if attr != "" {
			fmt.Fprintf(&b, "\x1b[%sm", attr)
		}
		b.WriteString(fit(l.text, w))
		b.WriteString("\x1b[0m")
		if i < len(s.lines)-1 {
			b.WriteString("\r\n")
		}
	}
	if s.curX >= 0 {
		fmt.Fprintf(&b, "\x1b[%d;%dH\x1b[?25h", len(s.lines), s.curX+1)
	}
	out.Write(b.Bytes())
}

// Log is where the log of the tool goes while the screen is up. What
// is written to a terminal that is drawn on would tear it. The last
// line is shown at the bottom.
type Log struct {
	lines chan string
}

func NewLog() *Log { return &Log{lines: make(chan string, 64)} }

func (l *Log) Write(p []byte) (int, error) {
	for _, s := range strings.Split(strings.TrimSpace(string(p)), "\n") {
		// The time and date are of no use on one line that is
		// replaced by the next.
		if f := strings.SplitN(s, " ", 3); len(f) == 3 && strings.Count(f[0], "/") == 2 {
			s = f[2]
		}
		select {
		case l.lines <- s:
		default: // nobody reads, as when the screen has been taken down
		}
	}
	return len(p), nil
}

// Run shows the tool on the terminal until the user leaves. url is
// where the server answers.
func Run(ctx context.Context, url string, log *Log) error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("-tui needs a terminal to draw on")
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer escapes()()
	// The other screen, so that what was on the terminal is there
	// again after.
	os.Stdout.WriteString("\x1b[?1049h\x1b[2J")
	defer func() {
		os.Stdout.WriteString("\x1b[?25h\x1b[?1049l")
		term.Restore(fd, old)
	}()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	m := newModel(ctx, url)
	m.w, m.h, _ = term.GetSize(int(os.Stdout.Fd()))
	colours := os.Getenv("NO_COLOR") == ""

	typed := make(chan []byte, 16)
	go input(os.Stdin, typed)
	news := make(chan struct{}, 1)
	go m.c.events(ctx, func() {
		select {
		case news <- struct{}{}:
		default:
		}
	})
	// A terminal that is made larger or smaller is seen here. There
	// is a signal for it, but not on every system.
	size := time.NewTicker(300 * time.Millisecond)
	defer size.Stop()

	m.fetch("Reading…", "GET", "/api/topology", nil)
	for {
		paint(os.Stdout, m.view(), m.w, colours)
		select {
		case <-ctx.Done():
			return nil
		case b, ok := <-typed:
			if !ok {
				return nil
			}
			for _, k := range parse(b) {
				if !m.press(k) {
					return nil
				}
			}
			if id := m.console; id != "" {
				m.console = ""
				m.runConsole(id, fd, typed)
				m.w, m.h, _ = term.GetSize(int(os.Stdout.Fd()))
				os.Stdout.WriteString("\x1b[2J")
			}
		case fn := <-m.results:
			fn()
		case <-news:
			// Quietly. It is the tool that asks, not the user.
			go func() {
				var t topo
				if m.c.call(ctx, "GET", "/api/topology", nil, &t) == nil {
					m.results <- func() {
						m.topo = t
						m.settle()
					}
				}
			}()
		case s := <-log.lines:
			if m.busy == 0 {
				m.note, m.noteBad = s, false
			}
		case <-size.C:
			if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && (w != m.w || h != m.h) {
				m.w, m.h = w, h
				os.Stdout.WriteString("\x1b[2J")
			}
		}
	}
}
