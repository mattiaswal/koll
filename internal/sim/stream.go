package sim

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// A fake device serves notification streams the way Infix does: a
// subscription is made with an operation, which answers with where to
// read it, and is then read as server-sent events.

// subscription is one stream a client has asked for.
type subscription struct {
	// state is set for a subscription to changes in the operational
	// datastore. The other kind is the NETCONF stream, which tells
	// about changes to the configuration.
	state bool
	ch    chan []byte
	patch int  // the changes sent so far, which they are numbered by
	open  bool // a client is reading it
}

func event(name string, body obj) []byte {
	raw, _ := json.Marshal(obj{"ietf-restconf:notification": obj{name: body, "eventTime": time.Now().UTC().Format(time.RFC3339Nano)}})
	return raw
}

// subscribe answers the establish-subscription operation.
func (d *Device) subscribe(w http.ResponseWriter, r *http.Request) {
	d.subMu.Lock()
	refuse := d.NoStreams
	d.subMu.Unlock()
	if refuse {
		// What Infix answered before it served streams.
		fail(w, http.StatusBadRequest, "invalid-value", "Request scheme and host information is required to establish subscription.")
		return
	}
	var in struct {
		Input map[string]any `json:"ietf-subscribed-notifications:input"`
	}
	raw, _ := io.ReadAll(r.Body)
	if json.Unmarshal(raw, &in) != nil || in.Input == nil {
		fail(w, http.StatusBadRequest, "invalid-value", "no input")
		return
	}
	_, named := in.Input["stream"]
	d.subMu.Lock()
	d.nsub++
	id := d.nsub
	if d.subs == nil {
		d.subs = map[string]*subscription{}
	}
	d.subs[fmt.Sprint(id)] = &subscription{state: !named, ch: make(chan []byte, 64)}
	d.subMu.Unlock()
	w.Header().Set("Content-Type", "application/yang-data+json")
	json.NewEncoder(w).Encode(obj{"ietf-subscribed-notifications:output": obj{
		"id": id,
		"ietf-restconf-subscribed-notifications:uri": fmt.Sprintf("http://%s/streams/subscribed/%d", r.Host, id),
	}})
}

// unsubscribe answers the delete-subscription operation.
func (d *Device) unsubscribe(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Input struct {
			ID int `json:"id"`
		} `json:"ietf-subscribed-notifications:input"`
	}
	raw, _ := io.ReadAll(r.Body)
	json.Unmarshal(raw, &in)
	id := fmt.Sprint(in.Input.ID)
	d.subMu.Lock()
	s := d.subs[id]
	if s != nil {
		close(s.ch)
		delete(d.subs, id)
		d.ended++
	}
	d.subMu.Unlock()
	if s == nil {
		fail(w, http.StatusBadRequest, "invalid-value", "no such subscription")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// stream serves a subscription until the client goes away or the
// device restarts.
func (d *Device) stream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/streams/subscribed/")
	if d.Busy {
		fail(w, http.StatusTooManyRequests, "resource-denied", "too many streams")
		return
	}
	out, ok := w.(http.Flusher)
	d.subMu.Lock()
	sub := d.subs[id]
	taken := sub != nil && sub.open
	if sub != nil && ok && !taken {
		sub.open = true
	}
	d.subMu.Unlock()
	switch {
	case sub == nil || !ok:
		fail(w, http.StatusNotFound, "invalid-value", "no such subscription")
		return
	case taken:
		fail(w, http.StatusConflict, "in-use", "the stream has a reader")
		return
	}
	// The subscription outlives its reader, as on Infix, where it is
	// kept for a minute. Here it stays until the client ends it or the
	// device restarts.
	defer func() {
		d.subMu.Lock()
		sub.open = false
		d.subMu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(ev []byte) {
		fmt.Fprintf(w, "data: %s\n\n", ev)
		out.Flush()
	}
	if sub.state {
		// It begins with all that it covers.
		send(event("ietf-yang-push:push-update", obj{"id": id, "datastore-contents": obj{}}))
	} else {
		fmt.Fprint(w, ": open\n\n")
		out.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			send(ev)
		}
	}
}

// tell sends a change at target to the clients that listen. config
// says that it was the configuration that changed, which the NETCONF
// stream tells about. A change of configuration shows in the state too.
func (d *Device) tell(target string, config bool) {
	edit := event("ietf-netconf-notifications:netconf-config-change", obj{"datastore": "running"})
	d.subMu.Lock()
	defer d.subMu.Unlock()
	for _, s := range d.subs {
		ev := edit
		if s.state {
			// Changes are numbered from 1 in each subscription.
			s.patch++
			if s.patch == d.LosePatch {
				continue
			}
			ev = event("ietf-yang-push:push-change-update", obj{"datastore-changes": obj{"yang-patch": obj{
				"patch-id": fmt.Sprintf("patch-%d", s.patch),
				"edit":     []obj{{"edit-id": "edit-1", "operation": "replace", "target": target}},
			}}})
		} else if !config {
			continue
		}
		select {
		case s.ch <- ev:
		default: // nobody reads it
		}
	}
}

// dropStreams ends every stream, as when the device goes down.
func (d *Device) dropStreams() {
	d.subMu.Lock()
	for id, s := range d.subs {
		close(s.ch)
		delete(d.subs, id)
	}
	d.subMu.Unlock()
}

// SetAlarms gives the device other alarms, by severity, and tells the
// clients that listen.
func (d *Device) SetAlarms(alarms map[string]string) {
	d.mu.Lock()
	d.Alarms = alarms
	d.mu.Unlock()
	d.tell("/ietf-alarms:alarms/alarm-list/last-changed", false)
}

// ServeStreams switches the streams of a running device on or off, as
// new software does.
func (d *Device) ServeStreams(on bool) {
	d.subMu.Lock()
	d.NoStreams = !on
	d.subMu.Unlock()
}

// Ended is how many subscriptions clients have ended by asking, and
// not by just going away.
func (d *Device) Ended() int {
	d.subMu.Lock()
	defer d.subMu.Unlock()
	return d.ended
}

// Streams is how many streams clients have open to the device.
func (d *Device) Streams() int {
	d.subMu.Lock()
	defer d.subMu.Unlock()
	n := 0
	for _, s := range d.subs {
		if s.open {
			n++
		}
	}
	return n
}
