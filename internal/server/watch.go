package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/restconf"
)

// A device that can, tells this server when something on it changes.
// The server holds a notification stream open to each device, RESTCONF
// over server-sent events, and reads a device again when it says so.
// The page in turn holds a stream open to this server and draws the map
// again when told. Nothing is asked for on a timer, so a change shows
// in about the time it takes to read the device, and a network where
// nothing happens is left alone.
//
// A device without such streams, which is Infix before they were
// served, is covered by the alarm poll as before, and the rest of it is
// read when the user asks.

var (
	// watchIdle is how long a stream may say nothing before it is
	// taken to be dead. Infix sends a line every 55 seconds.
	watchIdle = 150 * time.Second
	// watchSettle is how long to wait after a device has said that
	// something changed before reading it. One change on a device is
	// often told in several events, a link that goes down takes
	// addresses and neighbors with it, and one read is to cover them.
	watchSettle = 300 * time.Millisecond
	// watchRetry is how soon a stream that broke is tried again, and
	// watchRetryMax the longest it takes when it keeps breaking.
	watchRetry    = 3 * time.Second
	watchRetryMax = time.Minute
	// watchNoStreams is how soon a device without streams is asked
	// again. It gets them with new software.
	watchNoStreams = 5 * time.Minute
)

// What the state subscription covers: all that the map shows of a
// device apart from its configuration, which has a stream of its own.
const watchFilter = "/ietf-interfaces:interfaces | /ieee802-dot1ab-lldp:lldp | /ietf-alarms:alarms/alarm-list"

// feed tells the pages that something has changed.
type feed struct {
	mu   sync.Mutex
	seq  int           // goes up with every change
	wake chan struct{} // closed, and replaced, when it does
	live map[string]bool
}

// changed says that what the pages show is no longer what there is.
func (s *Server) changed() {
	f := &s.feed
	f.mu.Lock()
	f.seq++
	if f.wake != nil {
		close(f.wake)
	}
	f.wake = make(chan struct{})
	f.mu.Unlock()
}

func (f *feed) now() (int, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wake == nil {
		f.wake = make(chan struct{})
	}
	return f.seq, f.wake
}

// streaming says whether a device has a stream open here, and so tells
// about its alarms by itself.
func (s *Server) streaming(id string) bool {
	s.feed.mu.Lock()
	defer s.feed.mu.Unlock()
	return s.feed.live[id]
}

func (s *Server) setStreaming(id string, on bool) {
	s.feed.mu.Lock()
	if s.feed.live == nil {
		s.feed.live = map[string]bool{}
	}
	if on {
		s.feed.live[id] = true
	} else {
		delete(s.feed.live, id)
	}
	s.feed.mu.Unlock()
}

// events is the stream a page listens to. It sends a number when the
// page opens it, and again each time the number has gone up. The page
// then reads the topology again.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	out, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, "this connection cannot stream")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	alive := time.NewTicker(15 * time.Second)
	defer alive.Stop()
	for {
		seq, wake := s.feed.now()
		fmt.Fprintf(w, "data: {\"seq\":%d}\n\n", seq)
		out.Flush()
		for waiting := true; waiting; {
			// A page that listens is a page that is open, which is
			// what the alarm poll goes by.
			s.alarms.mu.Lock()
			s.alarms.asked = time.Now()
			s.alarms.mu.Unlock()
			select {
			case <-r.Context().Done():
				return
			case <-wake:
				waiting = false
			case <-alive.C:
				fmt.Fprint(w, ": still here\n\n")
				out.Flush()
			}
		}
	}
}

// Watch keeps a stream open to every device in the project until ctx
// ends. Devices that are added later are picked up, and those that are
// removed are let go.
func (s *Server) Watch(ctx context.Context) {
	type watched struct {
		dev  project.Device
		stop context.CancelFunc
	}
	running := map[string]watched{}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		now := map[string]project.Device{}
		for _, d := range s.proj.Devices() {
			now[d.ID] = d
		}
		for id, w := range running {
			// Another address or login is another device to watch.
			if d, ok := now[id]; !ok || d != w.dev {
				w.stop()
				delete(running, id)
			}
		}
		for id, d := range now {
			if _, ok := running[id]; !ok {
				dctx, stop := context.WithCancel(ctx)
				running[id] = watched{d, stop}
				go s.watchDevice(dctx, d)
			}
		}
		select {
		case <-ctx.Done():
			for _, w := range running {
				w.stop()
			}
			return
		case <-t.C:
		}
	}
}

var errNoStreams = errors.New("the device has no notification streams")

// watchDevice follows one device for as long as ctx lasts, opening its
// streams again when they break.
func (s *Server) watchDevice(ctx context.Context, d project.Device) {
	wait := watchRetry
	again := false
	for ctx.Err() == nil {
		opened, err := s.follow(ctx, d, again)
		s.setStreaming(d.ID, false)
		if ctx.Err() != nil {
			return
		}
		pause := wait
		switch {
		case errors.Is(err, errNoStreams):
			pause = watchNoStreams
		case opened:
			// It worked and then broke. The device has most likely
			// gone away or restarted, and the page should show which.
			wait = watchRetry
			pause = wait
			s.probe(ctx, d)
			s.changed()
			again = true
		default:
			wait = min(2*wait, watchRetryMax)
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// what a device has said changed.
const (
	nothing = iota
	alarmsOnly
	anything
)

// follow opens the streams of a device and acts on what comes on them,
// until one of them breaks. It reports whether the streams were open
// at all. catchUp is set when they have been open before: what was
// missed in between is then read.
func (s *Server) follow(ctx context.Context, d project.Device, catchUp bool) (opened bool, err error) {
	c := s.client(d)
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	config, err1 := c.Subscribe(sctx, restconf.Stream("NETCONF"))
	state, err2 := c.Subscribe(sctx, restconf.OnChange("operational", watchFilter))
	cancel()
	if err1 != nil || err2 != nil {
		// A device that answers, but not with a stream, has none.
		var refused *restconf.Error
		if errors.As(errors.Join(err1, err2), &refused) {
			return false, errNoStreams
		}
		return false, errors.Join(err1, err2)
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	said := make(chan int, 64)
	broke := make(chan error, 2)
	first := true // the state stream begins with all it covers, which is no change
	go func() {
		broke <- c.Events(ctx, config, watchIdle, func([]byte) { said <- anything })
	}()
	go func() {
		broke <- c.Events(ctx, state, watchIdle, func(ev []byte) {
			if first {
				first = false
				s.setStreaming(d.ID, true)
				return
			}
			if what := changeIn(ev); what != nothing {
				said <- what
			}
		})
	}()

	if catchUp {
		said <- anything
	}
	for {
		var what int
		select {
		case err := <-broke:
			return true, err
		case what = <-said:
		}
		// Wait until the device has gone quiet, but not for ever.
		for settle, limit := time.NewTimer(watchSettle), time.After(5*watchSettle); ; {
			select {
			case more := <-said:
				what = max(what, more)
				settle.Reset(watchSettle)
				continue
			case <-limit:
			case <-settle.C:
			}
			settle.Stop()
			break
		}
		if what == alarmsOnly {
			s.readAlarms(ctx, c, d)
		} else {
			s.probe(ctx, d)
		}
		s.changed()
	}
}

// changeIn tells what an event on the state stream is about.
func changeIn(event []byte) int {
	var ev struct {
		N struct {
			Change *struct {
				Changes struct {
					Patch struct {
						Edit []struct {
							Target string `json:"target"`
						} `json:"edit"`
					} `json:"yang-patch"`
				} `json:"datastore-changes"`
			} `json:"ietf-yang-push:push-change-update"`
		} `json:"ietf-restconf:notification"`
	}
	if json.Unmarshal(event, &ev) != nil || ev.N.Change == nil {
		return anything // not understood, so read it all
	}
	what := nothing
	for _, e := range ev.N.Change.Changes.Patch.Edit {
		switch {
		// The counters of an interface come along when something
		// else on it changes, and now and then on their own. They
		// are not shown and are no reason to read the device.
		case strings.Contains(e.Target, "/statistics/"):
		case strings.HasPrefix(e.Target, "/ietf-alarms:"):
			what = max(what, alarmsOnly)
		default:
			what = anything
		}
	}
	return what
}

// readAlarms reads only the alarms of a device, which is one small
// request where a whole read is some ten.
func (s *Server) readAlarms(ctx context.Context, c *restconf.Client, d project.Device) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := device.ReadAlarms(ctx, c)
	if err != nil {
		return
	}
	// The info is shared with whoever reads the topology, so it is
	// replaced by a copy, not changed.
	s.mu.Lock()
	if p := s.probes[d.ID]; p.info != nil {
		next := *p.info
		next.Alarms = list
		p.info = &next
		s.probes[d.ID] = p
	}
	s.mu.Unlock()
}
