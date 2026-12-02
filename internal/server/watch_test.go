package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mattiaswal/koll/internal/project"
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

// shown is what the topology says about one switch.
type shown struct {
	Config   string
	Alarm    string // the worst one
	Followed bool
}

func show(t *testing.T, s *server.Server, label string) shown {
	t.Helper()
	var topo struct {
		Nodes []struct {
			ID, Label string
			Info      struct {
				Config string
				Alarms []struct{ Text string }
			}
		}
		Followed []string
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &topo) != nil {
		t.Fatalf("GET /api/topology: %d %s", rec.Code, rec.Body)
	}
	for _, n := range topo.Nodes {
		if n.Label != label {
			continue
		}
		out := shown{Config: n.Info.Config, Followed: slices.Contains(topo.Followed, n.ID)}
		if len(n.Info.Alarms) > 0 {
			out.Alarm = n.Info.Alarms[0].Text
		}
		return out
	}
	t.Fatalf("%s is not on the map", label)
	return shown{}
}

func config(t *testing.T, s *server.Server, label string) string {
	t.Helper()
	return show(t, s, label).Config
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
	s, n, _ := watched(t)
	dev(n, "core1").SetAlarms(map[string]string{"critical": "Power supply 2 failed"})
	until(t, "the alarm to show", func() bool { return show(t, s, "core1").Alarm == "Power supply 2 failed" })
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
	until(t, "an alarm after the restart", func() bool { return show(t, s, "core1").Alarm == "Fan failed" })
}

// A device that does not serve streams is not followed, and the page
// is told so. It is tried again, and followed once it does.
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
	if show(t, s, "core1").Followed || !show(t, s, "core2").Followed {
		t.Fatal("the topology does not say which devices are followed")
	}

	old.ServeStreams(true)
	until(t, "core1 to be tried again", func() bool { return show(t, s, "core1").Followed })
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

// The streams of a device that is let go of are handed back to it, so
// that they do not count against how many this machine may have.
func TestWatchHandsItsStreamsBack(t *testing.T) {
	s, n, ids := watched(t)
	call(t, s, "DELETE", "/api/devices/"+ids["access2"], nil, 200)
	until(t, "both subscriptions to be ended", func() bool { return dev(n, "access2").Ended() == 2 })
}

// The device numbers its changes. When a number is skipped a change
// was lost, and nobody knows what it was about, so the whole device is
// read and not only what the next change names.
func TestWatchReadsAllAfterALostChange(t *testing.T) {
	s, n, _ := watched(t)
	core1 := dev(n, "core1")
	core1.LosePatch = 1
	// Something changes on the device, and the word about it is lost.
	core1.SetConfig("e7", map[string]any{"description": "nobody was told"})
	core1.SetAlarms(map[string]string{"major": "lost"})
	// The next change is only about the alarms.
	core1.SetAlarms(map[string]string{"critical": "Fan failed"})
	until(t, "the alarm to show", func() bool { return show(t, s, "core1").Alarm == "Fan failed" })
	until(t, "the lost change to show", func() bool { return config(t, s, "core1") == "unsaved" })
}

// A device that was not read when the tool started, as one that was
// not up yet, is read when its streams open.
func TestWatchReadsADeviceThatWasNotRead(t *testing.T) {
	n := sim.Demo()
	n.Start()
	t.Cleanup(n.Close)
	proj, _ := project.Open("")
	if _, err := proj.Add(project.Device{Address: dev(n, "core1").Address(), Username: sim.User, Password: sim.Pass}); err != nil {
		t.Fatal(err)
	}
	s := server.New(proj, fstest.MapFS{})
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go s.Watch(ctx)
	// Until it is read it is on the map under its address.
	until(t, "core1 to be read", func() bool {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
		return strings.Contains(rec.Body.String(), `"label":"core1"`)
	})
}

// A read that nobody on a page asked for is told to the pages.
func TestAReadIsToldToThePages(t *testing.T) {
	s, _, _ := demo(t)
	before := s.Seq()
	s.ProbeAll(t.Context())
	if s.Seq() == before {
		t.Fatal("the pages were not told")
	}
}

// A device that refuses to open a stream, as when it has too many open
// already, is not followed, and is not asked again and again as if its
// streams had been open and had broken.
func TestWatchBacksOffFromARefusedStream(t *testing.T) {
	s, n, ids := demo(t)
	dev(n, "core1").Busy = true
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go s.Watch(ctx)
	until(t, "the other streams to open", func() bool {
		for name, id := range ids {
			if name != "core1" && !s.Streaming(id) {
				return false
			}
		}
		return true
	})
	before := s.Seq()
	time.Sleep(400 * time.Millisecond)
	if s.Streaming(ids["core1"]) {
		t.Fatal("core1 refuses its streams and is said to have one open")
	}
	if now := s.Seq(); now != before {
		t.Fatalf("the pages were told %d times about a device that only refuses", now-before)
	}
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
