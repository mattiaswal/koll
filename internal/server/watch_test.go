package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

// until waits for cond, and fails the test with what when it takes too
// long.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// watched is the demo network with a stream open to every switch.
func watched(t *testing.T) (*server.Server, *sim.Network, map[string]string) {
	t.Helper()
	s, n, ids := demo(t)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go s.Watch(ctx)
	until(t, "the streams to open", func() bool {
		for _, id := range ids {
			if !s.Streaming(id) {
				return false
			}
		}
		return true
	})
	return s, n, ids
}

// config is whether a switch has unsaved changes, as the topology says.
func config(t *testing.T, s *server.Server, label string) string {
	t.Helper()
	var topo configStates
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &topo) != nil {
		t.Fatalf("GET /api/topology: %d %s", rec.Code, rec.Body)
	}
	return states(topo)[label]
}

// A change made on a device behind the tool's back shows in the tool
// without anyone asking for a refresh.
func TestWatchShowsAChange(t *testing.T) {
	s, n, _ := watched(t)
	if st := config(t, s, "core1"); st != "saved" {
		t.Fatalf("core1 is %q before anything was changed", st)
	}
	before := s.Seq()

	c := restconf.New(dev(n, "core1").Address(), sim.User, sim.Pass, false)
	err := c.Patch(t.Context(), "/data/ietf-interfaces:interfaces", map[string]any{
		"ietf-interfaces:interfaces": map[string]any{"interface": []any{
			map[string]any{"name": "e7", "description": "changed behind the tool's back"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "the change to show", func() bool { return config(t, s, "core1") == "unsaved" })
	if s.Seq() == before {
		t.Fatal("the pages were not told")
	}
}

// New alarms show without the alarm poll, and without reading the
// whole device.
func TestWatchShowsAlarms(t *testing.T) {
	s, n, ids := watched(t)
	dev(n, "core1").SetAlarms(map[string]string{"critical": "Power supply 2 failed"})
	until(t, "the alarm to show", func() bool {
		a := getAlarms(t, s).Alarms[ids["core1"]]
		return len(a) > 0 && a[0].Text == "Power supply 2 failed"
	})
}

// A device that restarts takes its streams with it. They are opened
// again when it is back, and what it then runs is read.
func TestWatchSurvivesARestart(t *testing.T) {
	s, n, ids := watched(t)
	core1 := dev(n, "core1")
	c := restconf.New(core1.Address(), sim.User, sim.Pass, false)
	if err := c.RPC(t.Context(), "ietf-system:system-restart", nil, nil); err != nil {
		t.Fatal(err)
	}
	until(t, "the streams to break", func() bool { return !s.Streaming(ids["core1"]) })
	until(t, "the streams to open again", func() bool { return s.Streaming(ids["core1"]) })

	// And they work: a change after the restart shows.
	core1.SetAlarms(map[string]string{"critical": "Fan failed"})
	until(t, "an alarm after the restart", func() bool {
		a := getAlarms(t, s).Alarms[ids["core1"]]
		return len(a) > 0 && a[0].Text == "Fan failed"
	})
}

// A device without streams is left to the alarm poll, and is asked
// again later, since it gets them with new software.
func TestWatchWithoutStreams(t *testing.T) {
	s, n, ids := demo(t)
	old := dev(n, "core1")
	old.NoStreams = true
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go s.Watch(ctx)
	until(t, "the other streams to open", func() bool { return s.Streaming(ids["core2"]) })
	if s.Streaming(ids["core1"]) {
		t.Fatal("core1 has no streams and is said to have one open")
	}

	// The alarm poll still covers it, and leaves the others alone.
	getAlarms(t, s)
	old.Alarms = map[string]string{"critical": "Power supply 2 failed"}
	s.PollAlarmsOnce(t.Context())
	if a := getAlarms(t, s).Alarms[ids["core1"]]; len(a) == 0 || a[0].Text != "Power supply 2 failed" {
		t.Fatalf("the alarm poll did not read core1: %+v", a)
	}

	old.ServeStreams(true)
	until(t, "core1 to be asked again", func() bool { return s.Streaming(ids["core1"]) })
}

// A device that is removed is let go of.
func TestWatchLetsGoOfARemovedDevice(t *testing.T) {
	s, n, ids := watched(t)
	if dev(n, "access2").Streams() != 2 {
		t.Fatalf("access2 has %d streams open, want 2", dev(n, "access2").Streams())
	}
	call(t, s, "DELETE", "/api/devices/"+ids["access2"], nil, 200)
	until(t, "the streams to close", func() bool { return dev(n, "access2").Streams() == 0 })
}

// The page is told over a stream of its own: a number when it starts
// to listen, and a higher one when there is something new.
func TestEventsToThePage(t *testing.T) {
	s, n, _ := watched(t)
	web := httptest.NewServer(s)
	defer web.Close()
	resp, err := web.Client().Get(web.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	lines := make(chan string, 16)
	go func() {
		rd := bufio.NewScanner(resp.Body)
		for rd.Scan() {
			if strings.HasPrefix(rd.Text(), "data:") {
				lines <- rd.Text()
			}
		}
	}()
	next := func() string {
		select {
		case l := <-lines:
			return l
		case <-time.After(5 * time.Second):
			t.Fatal("nothing came on the stream")
			return ""
		}
	}
	first := next()
	dev(n, "core1").SetAlarms(map[string]string{"critical": "Power supply 2 failed"})
	if second := next(); second == first {
		t.Fatalf("the same number twice: %s", first)
	}
}
