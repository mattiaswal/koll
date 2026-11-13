package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

// readUntil collects terminal output until want shows up.
func readUntil(t *testing.T, ctx context.Context, ws *websocket.Conn, want string) string {
	t.Helper()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q, got %q: %v", want, got.String(), err)
		}
		got.Write(data)
	}
	return got.String()
}

func TestConsole(t *testing.T) {
	n := sim.Demo()
	n.Start()
	defer n.Close()

	proj, _ := project.Open("")
	d, _ := proj.Add(project.Device{Address: n.Devices[0].Address(), Username: sim.User, Password: sim.Pass})
	s := server.New(proj, fstest.MapFS{})
	s.SSHAddr = n.SSHAddr
	web := httptest.NewServer(s)
	defer web.Close()
	url := "ws" + strings.TrimPrefix(web.URL, "http") + "/api/console/" + d.ID

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws, _, err := websocket.Dial(ctx, url+"?cols=100&rows=30", nil)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, ctx, ws, "admin@core1:/$ ")
	ws.Write(ctx, websocket.MessageText, []byte(`{"cols":120,"rows":40}`))
	ws.Write(ctx, websocket.MessageBinary, []byte("hostname\r"))
	if out := readUntil(t, ctx, ws, "admin@core1:/$ "); !strings.Contains(out, "\r\ncore1\r\n") {
		t.Fatalf("hostname gave %q", out)
	}
	ws.Write(ctx, websocket.MessageBinary, []byte("exit\r"))
	readUntil(t, ctx, ws, "Session closed.")
	ws.CloseNow()

	// The host key was stored on first contact. Another key is refused.
	saved, _ := proj.Device(d.ID)
	if !strings.HasPrefix(saved.SSHHostKey, "ssh-ed25519 ") {
		t.Fatalf("host key not stored: %q", saved.SSHHostKey)
	}
	proj.SetSSHHostKey(d.ID, "ssh-ed25519 AAAAsomethingelse")
	ws, _, err = websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, ctx, ws, "host key of")
	ws.CloseNow()

	// A page on another site gets neither a shell nor to change things.
	other := http.Header{"Origin": {"http://evil.example"}}
	if _, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: other}); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin console was not refused: %v %v", err, resp)
	}
	req, _ := http.NewRequest("POST", web.URL+"/api/refresh", nil)
	req.Header = other
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST got %d, want 403", resp.StatusCode)
	}
}
