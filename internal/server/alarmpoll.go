package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/device"
	"github.com/mattiaswal/koll/internal/restconf"
)

// alarmPoll keeps the alarms current between full reads of the devices.
//
// A full read is some ten requests per device, two of them the whole
// configuration, which is too much to repeat every few seconds. Alarms
// are what one wants to see right away, though, and a device says when
// its alarm list last changed and how many alarms it has. Asking for
// only those two values is one small request. The alarms themselves are
// read again only from a device where the answer is not what it was.
type alarmPoll struct {
	mu      sync.Mutex
	seq     int                         // goes up when any device's alarms change
	stamps  map[string]string           // device ID -> last answer about the list
	clients map[string]*restconf.Client // kept, so the connections are reused
	asked   time.Time                   // when a page last asked for alarms
}

// PollAlarms runs until ctx ends, looking for changed alarms every
// interval. It rests while no page is open, so a tool that nobody is
// looking at leaves the devices alone.
func (s *Server) PollAlarms(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.alarms.mu.Lock()
		watched := time.Since(s.alarms.asked) < 3*interval+5*time.Second
		s.alarms.mu.Unlock()
		if watched {
			s.pollAlarmsOnce(ctx)
		}
	}
}

// pollAlarmsOnce asks every device once and reads the alarms again
// where they have changed.
func (s *Server) pollAlarmsOnce(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range s.proj.Devices() {
		s.mu.Lock()
		info := s.probes[d.ID].info
		s.mu.Unlock()
		// Only a device that could be read, and only one that the
		// last read found to have the alarm model.
		if info == nil || !info.HasAlarms {
			continue
		}
		// A device with a stream open tells about its alarms itself.
		if s.streaming(d.ID) {
			continue
		}
		a := &s.alarms
		a.mu.Lock()
		c := a.clients[d.ID]
		if c == nil {
			c = s.client(d)
			a.clients[d.ID] = c
		}
		before := a.stamps[d.ID]
		a.mu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			var raw json.RawMessage
			if c.GetOper(ctx, "ietf-alarms:alarms/alarm-list?fields=number-of-alarms;last-changed", &raw) != nil {
				return // unreachable right now, the next round may do better
			}
			stamp := string(raw)
			if stamp == before {
				return
			}
			list, err := device.ReadAlarms(ctx, c)
			if err != nil {
				return
			}
			// The info is shared with whoever reads the topology, so
			// it is replaced by a copy, not changed.
			s.mu.Lock()
			if p := s.probes[d.ID]; p.info != nil {
				next := *p.info
				next.Alarms = list
				p.info = &next
				s.probes[d.ID] = p
			}
			s.mu.Unlock()
			a.mu.Lock()
			a.stamps[d.ID] = stamp
			a.seq++
			a.mu.Unlock()
			s.changed()
		}()
	}
	wg.Wait()
}

// getAlarms answers with the alarms of every device and a number that
// changes when any of them do, so a page can ask often and redraw only
// when there is something new. Asking is also what keeps the poll going.
func (s *Server) getAlarms(w http.ResponseWriter, r *http.Request) {
	s.alarms.mu.Lock()
	s.alarms.asked = time.Now()
	seq := s.alarms.seq
	s.alarms.mu.Unlock()

	out := map[string][]device.Alarm{}
	s.mu.Lock()
	for _, d := range s.proj.Devices() {
		if p := s.probes[d.ID]; p.info != nil {
			out[d.ID] = p.info.Alarms
			if out[d.ID] == nil {
				out[d.ID] = []device.Alarm{}
			}
		}
	}
	s.mu.Unlock()
	reply(w, map[string]any{"seq": seq, "alarms": out})
}
