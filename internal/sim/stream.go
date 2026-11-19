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

// stream serves a subscription until the client goes away or the
// device restarts.
func (d *Device) stream(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/streams/subscribed/")
	d.subMu.Lock()
	sub := d.subs[id]
	d.subMu.Unlock()
	out, ok := w.(http.Flusher)
	if sub == nil || !ok {
		fail(w, http.StatusNotFound, "invalid-value", "no such subscription")
		return
	}
	defer func() {
		d.subMu.Lock()
		delete(d.subs, id)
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
	change := event("ietf-yang-push:push-change-update", obj{"datastore-changes": obj{"yang-patch": obj{
		"patch-id": "patch", "edit": []obj{{"edit-id": "edit", "operation": "replace", "target": target}},
	}}})
	edit := event("ietf-netconf-notifications:netconf-config-change", obj{"datastore": "running"})
	d.subMu.Lock()
	defer d.subMu.Unlock()
	for _, s := range d.subs {
		ev := change
		if !s.state {
			if !config {
				continue
			}
			ev = edit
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

// Streams is how many streams clients have open to the device.
func (d *Device) Streams() int {
	d.subMu.Lock()
	defer d.subMu.Unlock()
	return len(d.subs)
}
