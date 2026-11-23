package restconf

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Subscription is a stream of notifications a device has agreed to
// send.
type Subscription struct {
	ID   int64  // what the device calls it, for Unsubscribe
	Path string // where the stream is read, for Events
}

// Subscribe asks the device for a stream of notifications, RFC 8650.
// input is the input of the establish-subscription operation: a named
// stream, or a datastore and a filter for the changes in it.
//
// The device removes a subscription that nobody reads within a minute.
func (c *Client) Subscribe(ctx context.Context, input map[string]any) (Subscription, error) {
	var out struct {
		Output struct {
			ID  int64  `json:"id"`
			URI string `json:"ietf-restconf-subscribed-notifications:uri"`
		} `json:"ietf-subscribed-notifications:output"`
	}
	err := c.RPC(ctx, "ietf-subscribed-notifications:establish-subscription",
		map[string]any{"ietf-subscribed-notifications:input": input}, &out)
	if err != nil {
		return Subscription{}, err
	}
	// The device builds the address from how it was asked, and may
	// get the host wrong behind a proxy. Only the path is taken, and
	// read on the address the device is known by here.
	u, err := url.Parse(out.Output.URI)
	if err != nil || u.Path == "" {
		return Subscription{}, fmt.Errorf("the device gave no stream to read: %q", out.Output.URI)
	}
	return Subscription{ID: out.Output.ID, Path: u.Path}, nil
}

// Unsubscribe ends a subscription, RFC 8639. A device lets one client have only
// so many streams, and holds on to one that was just dropped for a
// while, so a stream that is no longer wanted is handed back.
func (c *Client) Unsubscribe(ctx context.Context, sub Subscription) error {
	return c.RPC(ctx, "ietf-subscribed-notifications:delete-subscription",
		map[string]any{"ietf-subscribed-notifications:input": map[string]any{"id": sub.ID}}, nil)
}

// OnChange is the input for a subscription to the changes of a part of
// a datastore, RFC 8641. The filter is an XPath, and several parts can
// be asked for with | between them.
func OnChange(datastore, filter string) map[string]any {
	return map[string]any{
		"ietf-yang-push:datastore":              "ietf-datastores:" + datastore,
		"ietf-yang-push:datastore-xpath-filter": filter,
		"ietf-yang-push:on-change":              map[string]any{},
		"encoding":                              "encode-json",
	}
}

// Stream is the input for a subscription to a named notification
// stream, such as NETCONF.
func Stream(name string) map[string]any {
	return map[string]any{"stream": name, "encoding": "encode-json"}
}

// Events reads the event stream at path and calls fn with each event,
// until the stream ends or ctx does. It always returns an error saying
// why it stopped.
//
// A stream that says nothing for as long as idle is taken to be dead.
// The device sends a line now and then to show it is not, so idle has
// to be longer than the time between those.
func (c *Client) Events(ctx context.Context, path string, idle time.Duration, fn func(event []byte)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.SetBasicAuth(c.user, c.pass)

	// The client for ordinary requests gives up on one that takes long.
	// A stream is meant to.
	hc := &http.Client{Transport: c.hc.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the stream answered %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		return fmt.Errorf("the stream is not an event stream but %q", ct)
	}

	quiet := time.AfterFunc(idle, cancel)
	defer quiet.Stop()
	rd := bufio.NewReader(resp.Body)
	var data bytes.Buffer
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			if ctx.Err() != nil && err != io.EOF {
				return fmt.Errorf("the stream went quiet or was closed: %w", ctx.Err())
			}
			return fmt.Errorf("the stream ended: %w", err)
		}
		quiet.Reset(idle)
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			// An empty line ends an event.
			if data.Len() > 0 {
				fn(bytes.Clone(data.Bytes()))
				data.Reset()
			}
		case bytes.HasPrefix(line, []byte("data:")):
			data.Write(bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("data:")), []byte(" ")))
			data.WriteByte('\n')
		}
		// Comment lines, which is what the device keeps the stream
		// alive with, and the other fields of an event say nothing
		// that is used here.
	}
}
