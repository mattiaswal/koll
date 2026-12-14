// Package restconf is a small RFC 8040 client with the NMDA datastore
// extensions from RFC 8527 where the device has them.
package restconf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const mediaType = "application/yang-data+json"

// Error is a failed RESTCONF request.
type Error struct {
	Status  int
	Tag     string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("restconf: %d %s: %s", e.Status, e.Tag, e.Message)
	}
	return fmt.Sprintf("restconf: %d %s", e.Status, http.StatusText(e.Status))
}

// IsNotFound reports whether err is a RESTCONF 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

type Client struct {
	base string // scheme://host[:port]
	root string // API root, "/restconf" unless host-meta says otherwise
	user string
	pass string
	hc   *http.Client

	// nmda records whether the device has the RFC 8527 /ds resource:
	// 0 unknown, 1 yes, -1 no.
	nmda int

	// pin is the certificate the device has to show, see Pin.
	pinMu sync.Mutex
	pin   string
	seen  func(string)
}

// ErrCertChanged is for a device that shows another certificate than
// the one it is known by.
var ErrCertChanged = errors.New("the certificate of the device has changed since it was first seen. " +
	"If the device was reinstalled or reset, remove it from the project and add it again. If not, someone may be listening in")

// Pin makes the client take only the certificate with this
// fingerprint. With an empty one the first certificate the device
// shows is taken and kept, and seen is told about it, as with the host
// key of SSH. It does nothing for a client that verifies certificates,
// and nothing for plain HTTP.
func (c *Client) Pin(fingerprint string, seen func(fingerprint string)) {
	c.pinMu.Lock()
	c.pin, c.seen = fingerprint, seen
	c.pinMu.Unlock()
}

// Cert is the fingerprint of the certificate the device is held to:
// the one given to Pin, or the first one it showed.
func (c *Client) Cert() string {
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	return c.pin
}

func (c *Client) checkCert(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the device showed no certificate")
	}
	sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
	got := hex.EncodeToString(sum[:])
	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	if c.pin == "" {
		c.pin = got
		if c.seen != nil {
			c.seen(got)
		}
		return nil
	}
	if c.pin != got {
		return ErrCertChanged
	}
	return nil
}

// New returns a client for the device at addr, which is host[:port] or a
// full URL. HTTPS is assumed when no scheme is given. Device certificates
// are usually self-signed, so verification is off unless verifyTLS is set.
func New(addr, user, pass string, verifyTLS bool) *Client {
	if !strings.Contains(addr, "://") {
		addr = "https://" + addr
	}
	c := &Client{
		base: strings.TrimRight(addr, "/"),
		root: "/restconf",
		user: user,
		pass: pass,
	}
	conf := &tls.Config{}
	if !verifyTLS {
		// Nobody has signed the certificate, so it is not verified.
		// It is held to being the same one every time instead.
		conf.InsecureSkipVerify = true
		conf.VerifyConnection = c.checkCert
	}
	c.hc = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:     conf,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	return c
}

// Discover reads the API root from /.well-known/host-meta (RFC 8040 3.1).
// The default /restconf is kept when the device has no host-meta.
func (c *Client) Discover(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/.well-known/host-meta", nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var xrd struct {
		Link []struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
		} `xml:"Link"`
	}
	if xml.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&xrd) != nil {
		return nil
	}
	for _, l := range xrd.Link {
		if l.Rel == "restconf" && strings.HasPrefix(l.Href, "/") {
			c.root = strings.TrimRight(l.Href, "/")
		}
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path, contentType string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		raw, ok := body.(json.RawMessage)
		if !ok {
			var err error
			if raw, err = json.Marshal(body); err != nil {
				return nil, err
			}
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+c.root+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", mediaType)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	req.SetBasicAuth(c.user, c.pass)

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, parseError(resp.StatusCode, data)
	}
	return data, nil
}

func parseError(status int, body []byte) error {
	e := &Error{Status: status}
	var doc struct {
		Errors struct {
			Error []struct {
				Tag     string `json:"error-tag"`
				Message string `json:"error-message"`
			} `json:"error"`
		} `json:"ietf-restconf:errors"`
	}
	if json.Unmarshal(body, &doc) == nil && len(doc.Errors.Error) > 0 {
		e.Tag = doc.Errors.Error[0].Tag
		e.Message = doc.Errors.Error[0].Message
	}
	return e
}

func decode(data []byte, out any) error {
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// SetTimeout changes how long one request may take. The default suits
// reading a device for the map. An upgrade is worth waiting longer for.
func (c *Client) SetTimeout(d time.Duration) {
	c.hc.Timeout = d
}

// Fetch reads a file from the device outside the RESTCONF API, such as
// a YANG model. The path is from the root of the server.
func (c *Client) Fetch(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.user, c.pass)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Status: resp.StatusCode}
	}
	return data, nil
}

// Get reads path, which is relative to the API root, for example
// "/data/ietf-system:system".
func (c *Client) Get(ctx context.Context, path string, out any) error {
	data, err := c.do(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return err
	}
	return decode(data, out)
}

// GetOper reads operational state for a data path such as
// "ietf-interfaces:interfaces". It uses the NMDA operational datastore
// and falls back to /data on devices without RFC 8527.
func (c *Client) GetOper(ctx context.Context, dataPath string, out any) error {
	dataPath = strings.TrimLeft(dataPath, "/")
	if c.nmda >= 0 {
		err := c.Get(ctx, "/ds/ietf-datastores:operational/"+dataPath, out)
		if err == nil {
			c.nmda = 1
			return nil
		}
		// With NMDA still unknown, a 404 can mean either a missing
		// node or a missing /ds resource, so /data gets to answer.
		if c.nmda == 1 || !IsNotFound(err) {
			return err
		}
	}
	if err := c.Get(ctx, "/data/"+dataPath, out); err != nil {
		return err
	}
	if c.nmda == 0 {
		c.nmda = -1
	}
	return nil
}

// GetConfig reads running configuration for a data path. An empty path
// reads the whole datastore.
//
// The NMDA running datastore is asked first. On an NMDA server /data is
// the operational view even with content=config, so it reports values
// nobody configured, such as link-local addresses.
func (c *Client) GetConfig(ctx context.Context, dataPath string, out any) error {
	dataPath = strings.TrimLeft(dataPath, "/")
	if c.nmda >= 0 {
		err := c.Get(ctx, "/ds/ietf-datastores:running/"+dataPath, out)
		if err == nil {
			c.nmda = 1
			return nil
		}
		// With NMDA still unknown, a 404 can mean either a missing
		// node or a missing /ds resource, so /data gets to answer.
		if c.nmda == 1 || !IsNotFound(err) {
			return err
		}
	}
	return c.Get(ctx, "/data/"+dataPath+"?content=config", out)
}

// Patch merges body into the resource at path (plain PATCH, RFC 8040 4.6.1).
func (c *Client) Patch(ctx context.Context, path string, body any) error {
	_, err := c.do(ctx, http.MethodPatch, path, mediaType, body)
	return err
}

func (c *Client) Put(ctx context.Context, path string, body any) error {
	_, err := c.do(ctx, http.MethodPut, path, mediaType, body)
	return err
}

func (c *Client) Delete(ctx context.Context, path string) error {
	_, err := c.do(ctx, http.MethodDelete, path, "", nil)
	return err
}

// Action invokes an action on a data node, such as
// "ietf-interfaces:interfaces/interface=br0/infix-interfaces:bridge/get-forwarding-database".
// It takes no input. The output is given as the device names it, in an
// object of its own.
func (c *Client) Action(ctx context.Context, dataPath string, output any) error {
	data, err := c.do(ctx, http.MethodPost, "/data/"+dataPath, mediaType, nil)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := decode(data, &doc); err != nil {
		return err
	}
	for _, v := range doc {
		return decode(v, output)
	}
	return nil
}

// RPC invokes an operation such as "ietf-system:system-restart".
func (c *Client) RPC(ctx context.Context, name string, input, output any) error {
	data, err := c.do(ctx, http.MethodPost, "/operations/"+name, mediaType, input)
	if err != nil {
		return err
	}
	return decode(data, output)
}

// Datastore reads a whole NMDA datastore, such as "startup", as the
// device sends it. A device without RFC 8527 has no way to read
// anything but running, and gives an error.
func (c *Client) Datastore(ctx context.Context, name string) (json.RawMessage, error) {
	data, err := c.do(ctx, http.MethodGet, "/ds/ietf-datastores:"+name, "", nil)
	if IsNotFound(err) {
		return nil, fmt.Errorf("the device has no %s datastore to read (no NMDA support)", name)
	}
	return data, err
}

// CopyDatastore replaces datastore dst with the contents of src. Both are
// NMDA names such as "running" and "startup".
func (c *Client) CopyDatastore(ctx context.Context, src, dst string) error {
	data, err := c.do(ctx, http.MethodGet, "/ds/ietf-datastores:"+src, "", nil)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if err := c.Put(ctx, "/ds/ietf-datastores:"+dst, json.RawMessage(data)); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	return nil
}

// EscapeKey percent-encodes a list key for use in a path. A colon and a
// comma mean something in a RESTCONF path, so they are encoded too,
// which an IPv6 address as key needs.
func EscapeKey(s string) string {
	s = url.PathEscape(s)
	s = strings.ReplaceAll(s, ":", "%3A")
	return strings.ReplaceAll(s, ",", "%2C")
}
