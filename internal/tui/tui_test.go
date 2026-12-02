package tui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

	m := &model{c: &client{base: web.URL, hc: http.DefaultClient}, ctx: context.Background(), results: make(chan func(), 16), w: 120, h: 40}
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
	m := &model{w: 40, h: 8} // three rows for the list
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
