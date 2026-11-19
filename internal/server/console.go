package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/mattiaswal/koll/internal/project"
)

// sshAddr is where a device takes SSH: the host of its RESTCONF address
// on port 22.
func sshAddr(address string) string {
	host := address
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		host = u.Host
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return net.JoinHostPort(strings.Trim(host, "[]"), "22")
}

// hostKey accepts the key a device shows the first time and stores it.
// After that the device has to show the same key.
func (s *Server) hostKey(d project.Device) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		if d.SSHHostKey == "" {
			return s.proj.SetSSHHostKey(d.ID, got)
		}
		if d.SSHHostKey != got {
			return fmt.Errorf("the SSH host key of %s has changed since it was first seen (now %s). "+
				"If the device was replaced or reinstalled, remove it from the project and add it again",
				d.Address, ssh.FingerprintSHA256(key))
		}
		return nil
	}
}

// console is a terminal on a device. The browser end is a WebSocket:
// binary messages are terminal data in both directions, and a text
// message from the browser is {"cols":N,"rows":N} when its size changes.
func (s *Server) console(w http.ResponseWriter, r *http.Request) {
	d, ok := s.proj.Device(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "no device "+r.PathValue("id"))
		return
	}
	// Accept checks that the page comes from this server. Without it
	// any web page open in the user's browser could get a shell.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// A failure is written to the terminal, where the user is looking.
	quit := func(format string, a ...any) {
		ws.Write(ctx, websocket.MessageBinary, []byte("\r\n"+fmt.Sprintf(format, a...)+"\r\n"))
		ws.Close(websocket.StatusNormalClosure, "")
	}

	addr := s.SSHAddr(d.Address)
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User: d.Username,
		Auth: []ssh.AuthMethod{
			ssh.Password(d.Password),
			ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					answers[i] = d.Password
				}
				return answers, nil
			}),
		},
		HostKeyCallback: s.hostKey(d),
		Timeout:         10 * time.Second,
	})
	if err != nil {
		quit("Could not connect to %s: %v", addr, err)
		return
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		quit("Could not open a session: %v", err)
		return
	}
	defer sess.Close()

	size := func(v string, def int) int {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 1000 {
			return n
		}
		return def
	}
	cols, rows := size(r.URL.Query().Get("cols"), 80), size(r.URL.Query().Get("rows"), 24)
	if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{}); err != nil {
		quit("The device refused a terminal: %v", err)
		return
	}
	stdin, _ := sess.StdinPipe()
	stdout, _ := sess.StdoutPipe()
	stderr, _ := sess.StderrPipe()
	if err := sess.Shell(); err != nil {
		quit("The device refused a shell: %v", err)
		return
	}

	// Device to browser.
	out := make(chan struct{}, 2)
	for _, rd := range []io.Reader{stdout, stderr} {
		go func() {
			defer func() { out <- struct{}{} }()
			buf := make([]byte, 8192)
			for {
				n, err := rd.Read(buf)
				if n > 0 && ws.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}
	// Browser to device.
	go func() {
		defer cancel()
		for {
			typ, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				if _, err := stdin.Write(data); err != nil {
					return
				}
				continue
			}
			var msg struct{ Cols, Rows int }
			if json.Unmarshal(data, &msg) == nil && msg.Cols > 0 && msg.Rows > 0 {
				sess.WindowChange(msg.Rows, msg.Cols)
			}
		}
	}()

	select {
	case <-out:
		// The shell ended. Let the other stream drain before closing.
		select {
		case <-out:
		case <-time.After(200 * time.Millisecond):
		}
		quit("Session closed.")
	case <-ctx.Done():
	}
}

// sameOrigin refuses requests that change something when they come from
// another web site. The UI has no login, so without this a page on the
// internet could configure the network through the user's browser.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				fail(w, http.StatusForbidden, "request from another origin")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// GuardHost makes the server refuse requests made to a host name it
// does not know. The names given are known, as are localhost and every
// IP address.
//
// The check of the origin compares it with the host the request was
// made to, and a web site can make the two agree: it points its own
// name at 127.0.0.1 once its page is loaded, and the browser then sends
// its requests here under that name. An IP address cannot be pointed
// elsewhere, so a request made to one is what it looks like.
func (s *Server) GuardHost(names ...string) {
	s.hosts = append([]string{"localhost"}, names...)
}

func (s *Server) knownHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.hosts != nil {
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
			if _, err := netip.ParseAddr(host); err != nil && !slices.Contains(s.hosts, host) {
				fail(w, http.StatusForbidden, "this server is not known as "+host+". Open it by IP address, or start it with -host "+host)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
