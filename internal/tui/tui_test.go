package tui

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/topology"
)

// text is the screen as the user reads it.
func text(m *model) string {
	var b strings.Builder
	for _, l := range m.view().lines {
		b.WriteString(strings.TrimRight(l.text, " ") + "\n")
	}
	return b.String()
}

// wait lets what runs beside the screen finish, as the loop in Run
// does.
func wait(t *testing.T, m *model) {
	t.Helper()
	for deadline := time.After(20 * time.Second); m.busy > 0; {
		select {
		case fn := <-m.results:
			fn()
		case <-deadline:
			t.Fatal("still working")
		}
	}
}

func typed(m *model, s string) {
	for _, r := range s {
		switch r {
		case '\r':
			m.press(key{name: "enter"})
		case '\x1b':
			m.press(key{name: "esc"})
		default:
			m.press(key{r: r})
		}
	}
}

// A project with a password asks for that at the start, and it does
// for all the devices. P sets the password.
func TestTheProjectPassword(t *testing.T) {
	project.KDFTime, project.KDFMemory = 1, 64
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	file := filepath.Join(t.TempDir(), "net.json")
	start := func() *model {
		proj, err := project.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if len(proj.Devices()) == 0 {
			for _, d := range n.Devices {
				proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: sim.Pass})
			}
		}
		s := server.New(proj, fstest.MapFS{})
		s.ProbeAll(t.Context())
		web := httptest.NewServer(s)
		t.Cleanup(web.Close)
		m := newModel(context.Background(), web.URL)
		m.w, m.h = 120, 40
		m.fetch("Reading…", "GET", "/api/topology", nil)
		wait(t, m)
		return m
	}
	m := start()
	want(t, m, "the name of the project", "Koll  net  ")
	// A device is found by what is known of it. Asked again, the next.
	typed(m, "/dist\r")
	if id := build(&m.topo, tabDevices).rows[m.cur[tabDevices]].id; m.topo.node(id).Label != "dist1" {
		t.Fatalf("found %s", m.topo.node(id).Label)
	}
	typed(m, "/\r")
	if id := build(&m.topo, tabDevices).rows[m.cur[tabDevices]].id; m.topo.node(id).Label != "dist2" {
		t.Fatalf("found %s next", m.topo.node(id).Label)
	}
	typed(m, "/nothing\r")
	want(t, m, "nothing found", "No device has nothing.")
	typed(m, "Popen sesame\ropen sesam\r")
	want(t, m, "passwords that differ", "The two are not the same.")
	typed(m, "Popen sesame\ropen sesame\r")
	wait(t, m)
	want(t, m, "a password set", "The logins are saved in the project file.")

	m = start()
	want(t, m, "a start", "6 not logged in", "Project password, or Enter to log in by hand:")
	typed(m, "wrong\r")
	wait(t, m)
	want(t, m, "a wrong password", "wrong project password. Press P to try again.")
	typed(m, "\x1bPopen sesame\r")
	wait(t, m)
	want(t, m, "the project open", "The project is open.")
	// The devices are read after that, and show as they have been.
	// The test has no stream from the server to tell it, so it asks.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(text(m), "6 devices, 6 with alarms"); {
		if time.Now().After(deadline) {
			t.Fatalf("the devices were not read:\n%s", text(m))
		}
		time.Sleep(20 * time.Millisecond)
		m.reload()
		wait(t, m)
	}

	// Without an answer the logins are asked for.
	m = start()
	typed(m, "\r")
	want(t, m, "no project password", "Log in to 6 devices. User: admin")
}

// The tool is started on a project that has the devices but no login.
// It asks for the login, shows the devices, opens one, and saves a
// config that is not in startup.
func TestTheTerminalThroughTheServer(t *testing.T) {
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	for _, d := range n.Devices {
		if _, err := proj.Add(project.Device{Address: d.Address()}); err != nil {
			t.Fatal(err)
		}
	}
	s := server.New(proj, fstest.MapFS{})
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)

	m := newModel(context.Background(), web.URL)
	m.w, m.h = 120, 40
	m.fetch("Reading…", "GET", "/api/topology", nil)
	wait(t, m)
	if got := text(m); !strings.Contains(got, "6 devices, 6 not logged in") || !strings.Contains(got, "Log in to 6 devices. User: admin") {
		t.Fatalf("no login asked for:\n%s", got)
	}

	typed(m, "\rwrong\r")
	wait(t, m)
	if got := text(m); !strings.Contains(got, "No device took that login") {
		t.Fatalf("after a wrong password:\n%s", got)
	}
	typed(m, "l\r")
	if got := text(m); !strings.Contains(got, "Password for admin:\n") {
		t.Fatalf("no password asked for:\n%s", got)
	}
	typed(m, sim.Pass)
	if got := text(m); strings.Contains(got, "Password for admin: "+sim.Pass) || !strings.Contains(got, "Password for admin: "+strings.Repeat("*", len(sim.Pass))) {
		t.Fatalf("the password shows as it is typed:\n%s", got)
	}
	typed(m, "\r")
	wait(t, m)
	got := text(m)
	for _, want := range []string{"Logged in.", "6 devices, 6 with alarms", "access1", "core2"} {
		if !strings.Contains(got, want) {
			t.Fatalf("no %q after login:\n%s", want, got)
		}
	}

	// The lists are in name order, so core1 is the third row.
	typed(m, "jj\r")
	if got := text(m); !strings.Contains(got, "core1\n") || !strings.Contains(got, "Ports\n") || !strings.Contains(got, "saved to startup") {
		t.Fatalf("core1 is not open:\n%s", got)
	}

	// Something changes on core1 behind the tool's back.
	for _, d := range n.Devices {
		if d.Name == "core1" {
			d.SetConfig("e3", map[string]any{"enabled": false})
		}
	}
	typed(m, "r")
	wait(t, m)
	if got := text(m); !strings.Contains(got, "not saved to startup") {
		t.Fatalf("the change does not show:\n%s", got)
	}
	typed(m, "s")
	if got := text(m); !strings.Contains(got, "Save the running config to startup on core1? y/n") {
		t.Fatalf("no question before saving:\n%s", got)
	}
	typed(m, "y\r")
	wait(t, m)
	if got := text(m); !strings.Contains(got, "Saved on 1 device.") || strings.Contains(got, "not saved to startup") {
		t.Fatalf("after saving:\n%s", got)
	}

	typed(m, "2")
	if got := text(m); !strings.Contains(got, "[2 Links]") || !strings.Contains(got, "From") {
		t.Fatalf("the links do not show:\n%s", got)
	}
	if m.press(key{r: 'q'}) {
		t.Fatal("q does not leave")
	}
}

// What is longer than the terminal is wide is cut, and a list that is
// longer than it is high keeps the cursor in what shows.
func TestFitAndScroll(t *testing.T) {
	if got := fit("abcdef", 4); got != "abc…" {
		t.Fatalf("fit: %q", got)
	}
	if got := fit("ab", 4); got != "ab  " {
		t.Fatalf("fit: %q", got)
	}
	m := newModel(context.Background(), "")
	m.w, m.h = 40, 8 // three rows for the list
	for i := range 10 {
		m.topo.Nets = append(m.topo.Nets, topology.Net{Prefix: fmt.Sprintf("10.0.%d.0/24", i)})
	}
	m.tab = tabNets
	for range 7 {
		m.press(key{name: "down"})
	}
	s := m.view()
	if len(s.lines) != m.h || s.marked < 0 || !strings.HasPrefix(s.lines[s.marked].text, "10.0.7.0/24") {
		t.Fatalf("%d lines, row %d marked: %+v", len(s.lines), s.marked, s.lines)
	}
	m.press(key{name: "end"})
	m.press(key{name: "down"})
	if s := m.view(); !strings.HasPrefix(s.lines[s.marked].text, "10.0.9.0/24") {
		t.Fatalf("past the end: %+v", s.lines[s.marked])
	}
}

// started gives the terminal on the demo network, logged in.
func started(t *testing.T) (*model, *sim.Network) {
	t.Helper()
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	for _, d := range n.Devices {
		if _, err := proj.Add(project.Device{Address: d.Address(), Username: sim.User, Password: sim.Pass}); err != nil {
			t.Fatal(err)
		}
	}
	s := server.New(proj, fstest.MapFS{})
	s.ProbeAll(t.Context())
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)
	m := newModel(context.Background(), web.URL)
	m.w, m.h = 140, 50
	m.fetch("Reading…", "GET", "/api/topology", nil)
	wait(t, m)
	return m, n
}

// open opens a device by its name, as Enter on its row does.
func open(t *testing.T, m *model, name string) {
	t.Helper()
	for _, n := range m.topo.managed() {
		if n.Label == name {
			m.open, m.dcur = n.ID, 0
			return
		}
	}
	t.Fatalf("no device %s", name)
}

// on puts the cursor on the row of a port, or of an address when one
// is given.
func on(t *testing.T, m *model, port, addr string) {
	t.Helper()
	for i, l := range detail(&m.topo, m.open) {
		if l.port == port && l.addr == addr {
			m.dcur, m.dport, m.daddr = i, port, addr
			return
		}
	}
	t.Fatalf("no row for %s %s in:\n%s", port, addr, text(m))
}

func want(t *testing.T, m *model, what string, in ...string) {
	t.Helper()
	got := text(m)
	for _, s := range in {
		if !strings.Contains(got, s) {
			t.Fatalf("%s: no %q in:\n%s", what, s, got)
		}
	}
}

func simDevice(n *sim.Network, name string) *sim.Device {
	for _, d := range n.Devices {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// The link alarm of a port is shelved and taken back from its row.
func TestShelveFromThePortList(t *testing.T) {
	m, _ := started(t)
	open(t, m, "core1")
	on(t, m, "e3", "")
	typed(m, "x")
	wait(t, m)
	want(t, m, "after shelving", "no link, shelved")
	typed(m, "x")
	wait(t, m)
	if strings.Contains(text(m), "shelved") {
		t.Fatalf("still shelved:\n%s", text(m))
	}
	on(t, m, "lo", "")
	typed(m, "x")
	want(t, m, "on the loopback", "not an Ethernet port")
}

// An address is added to a port after its plan has been read, and
// removed again from its own row.
func TestAddressOnAPort(t *testing.T) {
	m, n := started(t)
	open(t, m, "core1")
	on(t, m, "e3", "")
	typed(m, "i")
	want(t, m, "the question", "Address for e3 on core1")
	typed(m, "10.9.9.1/24\r")
	wait(t, m)
	want(t, m, "the plan", "Change on core1", "10.9.9.1/24", "Apply? y/n")
	typed(m, "y\r")
	want(t, m, "before writing", "Save to startup as well? y/n")
	typed(m, "n\r")
	wait(t, m)
	want(t, m, "after adding", "Applied on core1.", "10.9.9.1/24", "set in config")
	if simDevice(n, "core1").Saved() {
		t.Fatal("saved to startup without a yes")
	}

	on(t, m, "e3", "10.9.9.1/24")
	typed(m, "-")
	wait(t, m)
	want(t, m, "the plan to remove", "Change on core1", "Apply? y/n")
	typed(m, "y\rn\r")
	wait(t, m)
	if got := text(m); strings.Contains(got, "10.9.9.1/24") {
		t.Fatalf("the address is still there:\n%s", got)
	}

	// An address that makes no sense is turned down by the server,
	// and nothing is asked.
	on(t, m, "e3", "")
	typed(m, "inot an address\r")
	wait(t, m)
	if m.prompt != nil || !m.noteBad {
		t.Fatalf("a bad address was not refused:\n%s", text(m))
	}
}

// The unused ports are listed and switched off after a yes.
func TestDisableUnusedPorts(t *testing.T) {
	m, n := started(t)
	typed(m, "p")
	wait(t, m)
	want(t, m, "the list", "Ports that are switched on and have a link alarm", "core1", "Switch these")
	typed(m, "y\r")
	want(t, m, "before writing", "Save to startup as well? y/n")
	typed(m, "n\r")
	wait(t, m)
	want(t, m, "the outcome", "core1: switched off")
	if simDevice(n, "core1").Config("e3")["enabled"] != false {
		t.Fatalf("e3 on core1: %v", simDevice(n, "core1").Config("e3"))
	}
	typed(m, "\x1b")
	if m.sheet != nil {
		t.Fatal("the outcome is not put away")
	}
	typed(m, "p")
	wait(t, m)
	want(t, m, "the second time", "There is nothing to disable")
}

// A backup is written where the tool was started, and a device is
// taken out of the project after a yes.
func TestBackupAndRemove(t *testing.T) {
	m, n := started(t)
	dir := t.TempDir()
	t.Chdir(dir)
	typed(m, "b")
	wait(t, m)
	want(t, m, "after the backup", "Backed up 6 of 6 devices to ")
	files, _ := filepath.Glob(filepath.Join(dir, "startup-config-*.zip"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	if st, _ := os.Stat(files[0]); st.Size() == 0 || st.Mode().Perm() != 0o600 {
		t.Fatalf("the zip: %d bytes, mode %v", st.Size(), st.Mode())
	}

	// The backup just made is what the devices have.
	typed(m, "R"+files[0]+"\rs\r")
	wait(t, m)
	want(t, m, "a restore with nothing to do", "Restore from startup-config-", "same as the backup", "No device differs from the backup")
	typed(m, "\x1b")
	// A device whose startup has changed since is offered, and written
	// back after a yes.
	n.Devices[0].SetStartup([]byte(`{"ietf-system:system":{"hostname":"other"}}`))
	typed(m, "R"+files[0]+"\rs\r")
	wait(t, m)
	want(t, m, "a restore", "differs from the backup", "Write the config back to startup on the 1 device that differs?")
	typed(m, "y\r")
	wait(t, m)
	want(t, m, "after the restore", "Restored from startup-config-", "restored", "Only startup was written.")
	typed(m, "\x1b")
	// Running is what is offered. The device runs what the backup
	// holds, so there is nothing to write.
	typed(m, "R"+files[0]+"\r\r")
	wait(t, m)
	want(t, m, "a restore to running", "same as the backup", "No device differs from the backup")
	typed(m, "\x1b")

	open(t, m, "access2")
	typed(m, "d")
	want(t, m, "the question", "Remove access2 from the project?")
	typed(m, "n\r")
	if len(m.topo.managed()) != 6 || m.open == "" {
		t.Fatal("removed on a no")
	}
	typed(m, "dy\r")
	wait(t, m)
	if len(m.topo.managed()) != 5 || m.open != "" {
		t.Fatalf("%d devices, open %q", len(m.topo.managed()), m.open)
	}
}

// An upgrade is started from a file on this machine and followed
// until it is done.
func TestUpgradeFromAFile(t *testing.T) {
	defer server.FastUpgrades()()
	poll := upgradePoll
	upgradePoll = 20 * time.Millisecond
	defer func() { upgradePoll = poll }()

	m, n := started(t)
	file := filepath.Join(t.TempDir(), "sim-2.0.pkg")
	os.WriteFile(file, []byte("2.0\nthe rest of the bundle\n"), 0o600)
	typed(m, "u")
	wait(t, m)
	want(t, m, "the first question", "Upgrade. Type of device (sim-8p): sim-8p")
	typed(m, "\r")
	typed(m, "/no/such/file\r")
	want(t, m, "a file that is not there", "There is no file /no/such/file.")
	typed(m, "u")
	wait(t, m)
	typed(m, "\r"+file+"\r")
	want(t, m, "the canary", "Canary, upgraded alone first", ": access1")
	typed(m, "\r")
	want(t, m, "how many at a time", "Send the file to how many devices at a time, 1 to 16: 4")
	typed(m, "\r")
	want(t, m, "the last question", "Install sim-2.0.pkg on 6 devices of type sim-8p and restart them? y/n")
	typed(m, "y\r")
	wait(t, m)
	want(t, m, "as it starts", "Upgrade of sim-8p with sim-2.0.pkg", "access1 (canary)")
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(text(m), "The upgrade is done."); {
		if time.Now().After(deadline) {
			t.Fatalf("the upgrade did not end:\n%s", text(m))
		}
		select {
		case fn := <-m.results:
			fn()
		case <-time.After(50 * time.Millisecond):
		}
	}
	want(t, m, "when done", "1.0 to 2.0")
	for _, d := range n.Devices {
		if _, v := d.Booted(); v != "2.0" {
			t.Fatalf("%s runs %s", d.Name, v)
		}
	}
	typed(m, "\x1b")
	wait(t, m)
	if m.sheet != nil {
		t.Fatal("the upgrade is not put away")
	}
}

// Tab fills in the software file as far as it can only be one thing.
func TestTabCompletesAPath(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "images", "old"), 0o700)
	for _, f := range []string{"images/infix-x86_64.pkg", "images/infix-aarch64.pkg", "images/.hidden", "notes.txt"} {
		os.WriteFile(filepath.Join(dir, f), nil, 0o600)
	}
	for _, c := range []struct {
		typed, want string
		among       []string
	}{
		{dir + "/im", dir + "/images/", nil},
		{dir + "/images/", dir + "/images/", []string{"infix-aarch64.pkg", "infix-x86_64.pkg", "old/"}},
		{dir + "/images/i", dir + "/images/infix-", []string{"infix-aarch64.pkg", "infix-x86_64.pkg"}},
		{dir + "/images/infix-x", dir + "/images/infix-x86_64.pkg", nil},
		{dir + "/images/.", dir + "/images/.hidden", nil},
		{dir + "/nothing", dir + "/nothing", nil},
		{"/no/such/dir/x", "/no/such/dir/x", nil},
	} {
		got, among := completePath(c.typed)
		if got != c.want || strings.Join(among, " ") != strings.Join(c.among, " ") {
			t.Errorf("%s: %q %v, want %q %v", c.typed, got, among, c.want, c.among)
		}
	}
	// Relative to where the tool was started, and from home.
	t.Chdir(dir)
	if got, _ := completePath("no"); got != "notes.txt" {
		t.Errorf("relative: %q", got)
	}
	t.Setenv("HOME", dir)
	if got, _ := completePath("~/im"); got != "~/images/" {
		t.Errorf("from home: %q", got)
	}

	// In the question itself.
	m := newModel(context.Background(), "")
	m.w, m.h = 100, 10
	m.ask("Software file on this machine", "", false, func(string) {})
	m.prompt.complete = completePath
	typed(m, "~/images/i")
	m.press(key{name: "tab"})
	if got := text(m); !strings.Contains(got, "Software file on this machine: ~/images/infix-\n") || !strings.Contains(got, "infix-aarch64.pkg  infix-x86_64.pkg") {
		t.Fatalf("after Tab:\n%s", got)
	}
	typed(m, "x")
	m.press(key{name: "tab"})
	if got := string(m.prompt.value); got != "~/images/infix-x86_64.pkg" {
		t.Fatalf("after the second Tab: %q", got)
	}
}

// An upgrade that is followed can be cancelled with c until the devices
// are restarted.
func TestUpgradeCancelled(t *testing.T) {
	defer server.FastUpgrades()()
	poll := upgradePoll
	upgradePoll = 20 * time.Millisecond
	defer func() { upgradePoll = poll }()

	m, n := started(t)
	for _, d := range n.Devices {
		d.SlowInstall = 500 * time.Millisecond
	}
	file := filepath.Join(t.TempDir(), "sim-2.0.pkg")
	os.WriteFile(file, []byte("2.0\nthe rest of the bundle\n"), 0o600)
	typed(m, "u")
	wait(t, m)
	typed(m, "\r"+file+"\r")
	typed(m, "\r\r")
	typed(m, "y\r")
	wait(t, m)
	want(t, m, "as it starts", "Upgrade of sim-8p with sim-2.0.pkg", "c cancel the upgrade")
	typed(m, "c")
	want(t, m, "the question", "Cancel the upgrade?")
	typed(m, "y\r")
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(text(m), "The upgrade was cancelled."); {
		if time.Now().After(deadline) {
			t.Fatalf("the upgrade was not cancelled:\n%s", text(m))
		}
		select {
		case fn := <-m.results:
			fn()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if strings.Contains(text(m), "c cancel the upgrade") {
		t.Errorf("a cancelled upgrade still offers to be cancelled:\n%s", text(m))
	}
	for _, d := range n.Devices {
		if _, v := d.Booted(); v != "1.0" {
			t.Fatalf("%s runs %s", d.Name, v)
		}
	}
}

// Started without a project, the tool asks which one to open before
// anything else. Tab fills in the name, and the project password is
// asked for after. A name that is not there makes a new project.
func TestChooseAProject(t *testing.T) {
	project.KDFTime, project.KDFMemory = 1, 64
	dir := t.TempDir()
	p, err := project.Create(filepath.Join(dir, "plant.json"))
	if err != nil {
		t.Fatal(err)
	}
	p.Add(project.Device{Address: "192.0.2.1", Username: "admin", Password: "s3cret"})
	p.SetPassword("open sesame")
	project.Create(filepath.Join(dir, "home.json"))
	start := func() *model {
		empty, _ := project.Open("")
		s := server.New(empty, fstest.MapFS{})
		s.Choose(dir)
		web := httptest.NewServer(s)
		t.Cleanup(web.Close)
		m := newModel(context.Background(), web.URL)
		m.w, m.h = 120, 40
		m.fetch("Reading…", "GET", "/api/topology", nil)
		wait(t, m)
		return m
	}
	m := start()
	want(t, m, "the projects", "Projects: home (0 devices)  plant (1 device, password)", "Project to open, or a name for a new one:")
	// Put away, it is asked again. There is nothing to do without.
	typed(m, "\r")
	wait(t, m)
	want(t, m, "asked again", "Project to open, or a name for a new one:")
	typed(m, "pl")
	m.press(key{name: "tab"})
	want(t, m, "the name filled in", "a new one: plant")
	typed(m, "\r")
	wait(t, m)
	want(t, m, "the project picked", "Koll  plant", "Project password, or Enter to log in by hand:")

	m = start()
	typed(m, "site 2\r")
	want(t, m, "a name that is not there", "There is no project called site 2. Make it? y/n:")
	typed(m, "y\r")
	wait(t, m)
	want(t, m, "the new project", "Koll  site 2")
	if _, _, err := project.Peek(filepath.Join(dir, "site 2.json")); err != nil {
		t.Fatalf("the new project has no file: %v", err)
	}
}

// A name from the network cannot make the terminal do anything.
func TestNamesAreMadePlain(t *testing.T) {
	got := fit("tv\x1b]0;owned\x07\x1b[2J\r\n", 40)
	if strings.ContainsAny(got, "\x1b\x07\r\n") || !strings.HasPrefix(got, "tv ]0;owned") {
		t.Fatalf("%q", got)
	}
}

// The terminal carries the key the server wants, and asks before the
// login is sent to a neighbor.
func TestKeyAndNeighbors(t *testing.T) {
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	proj.Add(project.Device{Address: n.Devices[0].Address(), Username: sim.User, Password: sim.Pass})
	s := server.New(proj, fstest.MapFS{})
	s.RequireKey("0123456789abcdef0123456789abcdef")
	s.ProbeAll(t.Context())
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)

	m := newModel(context.Background(), web.URL)
	m.w, m.h = 200, 40
	m.fetch("Reading…", "GET", "/api/topology", nil)
	wait(t, m)
	want(t, m, "a refusal without the key", "needs the key")

	m = newModel(context.Background(), web.URL+"/#key=0123456789abcdef0123456789abcdef")
	m.w, m.h = 200, 40
	m.fetch("Reading…", "GET", "/api/topology", nil)
	wait(t, m)
	if len(m.topo.managed()) != 1 || len(m.topo.Neighbors) == 0 {
		t.Fatalf("%d managed, %d neighbors", len(m.topo.managed()), len(m.topo.Neighbors))
	}
	typed(m, "n")
	want(t, m, "the question", "Send the login to")
	typed(m, "no\r")
	wait(t, m)
	if len(m.topo.managed()) != 1 {
		t.Fatal("added after a no")
	}
	typed(m, "ny\r")
	wait(t, m)
	if len(m.topo.managed()) < 2 {
		t.Fatalf("%d managed after a yes", len(m.topo.managed()))
	}
}
