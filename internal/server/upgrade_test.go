package server_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

type upgrade struct {
	State   string
	Error   string
	Devices []struct {
		ID, Label, State, Error, From, To string
		Canary                            bool
	}
}

// runUpgrade uploads a bundle whose version is 2.0 for the eight port
// switches, waits for the upgrade to end and returns how it went.
func runUpgrade(t *testing.T, h http.Handler, canary string) upgrade {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("type", "sim-8p")
	mw.WriteField("canary", canary)
	f, _ := mw.CreateFormFile("file", "sim-2.0.pkg")
	f.Write([]byte("2.0\nthe rest of the bundle\n"))
	mw.Close()

	req := httptest.NewRequest("POST", "/api/upgrade", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}

	var u upgrade
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/upgrade", nil))
		u = upgrade{}
		if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
			t.Fatal(err)
		}
		if u.State == "done" || u.State == "failed" {
			return u
		}
	}
	t.Fatalf("the upgrade did not end: %+v", u)
	return u
}

// versions is the software each demo switch runs.
func versions(n *sim.Network) map[string]string {
	out := map[string]string{}
	for _, d := range n.Devices {
		_, out[d.Name] = d.Booted()
	}
	return out
}

func TestUpgradeCanaryThenRest(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" || len(u.Devices) != 6 || !u.Devices[0].Canary || u.Devices[0].Label != "access1" {
		t.Fatalf("upgrade: %+v", u)
	}
	for _, d := range u.Devices {
		if d.State != "done" || d.From != "1.0" || d.To != "2.0" {
			t.Errorf("%s: %+v", d.Label, d)
		}
	}
	for name, v := range versions(n) {
		if v != "2.0" {
			t.Errorf("%s runs %s, want 2.0", name, v)
		}
	}

	// The map is read again when the upgrade ends.
	var topo struct {
		Nodes []struct {
			Info struct {
				Software struct{ Version, Compatible string }
			}
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/topology", nil))
	json.Unmarshal(rec.Body.Bytes(), &topo)
	if sw := topo.Nodes[0].Info.Software; sw.Version != "2.0" || sw.Compatible != "sim-8p" {
		t.Errorf("topology still shows %+v", sw)
	}
}

// A canary that fails stops the upgrade before any other device is
// touched, whether it fails to install or does not start the new
// software.
func TestUpgradeCanaryFails(t *testing.T) {
	defer server.FastUpgrades()()
	for _, tc := range []struct {
		name   string
		break_ func(d *sim.Device)
		want   string
	}{
		{"install", func(d *sim.Device) { d.FailInstall = "Signature verification failed" }, "Signature verification failed"},
		{"boot", func(d *sim.Device) { d.FailBoot = true }, "came back running primary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n, ids := demo(t)
			tc.break_(dev(n, "access1"))

			u := runUpgrade(t, s, ids["access1"])
			if u.State != "failed" || !strings.Contains(u.Error, "No other device was touched") {
				t.Fatalf("upgrade: %+v", u)
			}
			if c := u.Devices[0]; c.State != "failed" || !strings.Contains(c.Error, tc.want) {
				t.Errorf("canary: %+v", c)
			}
			for _, d := range u.Devices[1:] {
				if d.State != "skipped" {
					t.Errorf("%s: %+v", d.Label, d)
				}
			}
			for name, v := range versions(n) {
				if v != "1.0" {
					t.Errorf("%s runs %s after a failed canary, want 1.0", name, v)
				}
			}
		})
	}
}

// Without a canary every device is upgraded. One that fails does not
// hold back the others, but the upgrade as a whole has failed.
func TestUpgradeWithoutCanary(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	dev(n, "dist2").FailInstall = "No space left on device"

	u := runUpgrade(t, s, "")
	if u.State != "failed" || !strings.Contains(u.Error, "1 of 6") {
		t.Fatalf("upgrade: %+v", u)
	}
	for _, d := range u.Devices {
		want := "done"
		if d.Label == "dist2" {
			want = "failed"
		}
		if d.State != want || d.Canary {
			t.Errorf("%s: %+v", d.Label, d)
		}
	}
	if v := versions(n); v["dist2"] != "1.0" || v["core1"] != "2.0" {
		t.Errorf("versions: %v", v)
	}

	// Infix takes a .pkg file and nothing else.
	for _, name := range []string{"infix.img", "infix.qcow2", "pkg"} {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("type", "sim-8p")
		f, _ := mw.CreateFormFile("file", name)
		f.Write([]byte("2.0\n"))
		mw.Close()
		req := httptest.NewRequest("POST", "/api/upgrade", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), ".pkg file") {
			t.Fatalf("upload of %s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// A device type nobody has is refused.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("type", "other")
	f, _ := mw.CreateFormFile("file", "x.pkg")
	f.Write([]byte("x"))
	mw.Close()
	req := httptest.NewRequest("POST", "/api/upgrade", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("unknown type: %d %s", rec.Code, rec.Body)
	}
}
