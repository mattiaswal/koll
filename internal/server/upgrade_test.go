package server_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	startUpgrade(t, h, canary)
	return waitUpgrade(t, h)
}

func startUpgrade(t *testing.T, h http.Handler, canary string) {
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
}

func waitUpgrade(t *testing.T, h http.Handler) upgrade {
	t.Helper()
	var u upgrade
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/upgrade", nil))
		u = upgrade{}
		if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
			t.Fatal(err)
		}
		if u.State == "done" || u.State == "failed" || u.State == "cancelled" {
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

// The file is sent to the devices, in pieces. Nothing is fetched from
// this machine, so it does not matter that no address of it is known.
func TestUpgradeSendsTheFile(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	s.LocalAddr = func(string) (string, error) { return "", errors.New("not to be asked for") }

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	for _, d := range n.Devices {
		if _, v := d.Booted(); v != "2.0" || d.Pieces() < 2 {
			t.Errorf("%s runs %s after %d pieces, want 2.0 from several", d.Name, v, d.Pieces())
		}
	}
}

// A device with software from before the file could be sent to it
// fetches the file from this machine, as it always did.
func TestUpgradeOlderSoftwareFetches(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	for _, d := range n.Devices {
		d.NoUpload = true
	}

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	for _, d := range n.Devices {
		if _, v := d.Booted(); v != "2.0" || d.Pieces() != 0 {
			t.Errorf("%s runs %s after %d pieces, want 2.0 and none", d.Name, v, d.Pieces())
		}
	}
}

// A piece that the device stored without the answer getting back is
// sent again, and refused, since the device is past it. The file is
// then sent on from where the device says it is.
func TestUpgradeAnswerToPieceLost(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	dev(n, "access1").LoseUpload = 2

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if _, v := dev(n, "access1").Booted(); v != "2.0" {
		t.Errorf("access1 runs %s, want 2.0", v)
	}
	if got, other := dev(n, "access1").Pieces(), dev(n, "core1").Pieces(); got != other {
		t.Errorf("access1 stored %d pieces and core1 %d, want the same: none is sent twice", got, other)
	}
}

// A device that dropped the upload has to be sent the file from the
// start.
func TestUpgradeDeviceDropsTheFile(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	dev(n, "access1").DropUpload = 2

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if _, v := dev(n, "access1").Booted(); v != "2.0" {
		t.Errorf("access1 runs %s, want 2.0", v)
	}
	if got, other := dev(n, "access1").Pieces(), dev(n, "core1").Pieces(); got != other+2 {
		t.Errorf("access1 stored %d pieces and core1 %d, want two more: the two it dropped", got, other)
	}
}

// A device that is asked too often turns pieces away. They are sent
// again, it is no reason to give up.
func TestUpgradeDeviceAskedTooFast(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	dev(n, "access1").TooFast = 2

	u := runUpgrade(t, s, ids["access1"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if got, other := dev(n, "access1").Pieces(), dev(n, "core1").Pieces(); got != other {
		t.Errorf("access1 stored %d pieces and core1 %d, want the same", got, other)
	}
}

// An upgrade that is cancelled before the devices restart leaves every
// device on the software it ran, and starting it at the next restart
// too: what a device had time to install is taken out of its boot order
// again.
func TestUpgradeCancelled(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	for _, d := range n.Devices {
		d.SlowInstall = 300 * time.Millisecond
	}
	// Four devices are sent the file at a time. The other two wait for
	// their turn, and are never started.
	whole := func() bool {
		for _, d := range n.Devices {
			if d.Pieces() >= 4 {
				return true
			}
		}
		return false
	}
	startUpgrade(t, s, "")
	for deadline := time.Now().Add(5 * time.Second); !whole() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	post(t, s, "/api/upgrade/cancel", nil, nil, 200)

	u := waitUpgrade(t, s)
	if u.State != "cancelled" || !strings.Contains(u.Error, "No device was restarted") {
		t.Fatalf("upgrade: %+v", u)
	}
	for _, d := range u.Devices {
		if d.State != "skipped" {
			t.Errorf("%s: %+v", d.Label, d)
		}
	}
	for _, d := range n.Devices {
		if slot, v := d.Booted(); v != "1.0" || d.BootOrder()[0] != slot {
			t.Errorf("%s runs %s from %s and starts %s next, want 1.0 and the same slot", d.Name, v, slot, d.BootOrder()[0])
		}
	}
	untouched := 0
	for _, d := range n.Devices {
		if d.Pieces() == 0 {
			untouched++
		}
	}
	if untouched < 2 {
		t.Errorf("%d devices were never sent the file, want at least the 2 that waited for their turn", untouched)
	}
	// It is over, so there is nothing to cancel, and a new one can start.
	post(t, s, "/api/upgrade/cancel", nil, nil, 409)
	if u := runUpgrade(t, s, ""); u.State != "done" {
		t.Fatalf("upgrade after a cancelled one: %+v", u)
	}
}

// Once the devices are being restarted it is too late to cancel.
func TestUpgradeCancelTooLate(t *testing.T) {
	defer server.FastUpgrades()()
	s, _, _ := demo(t)
	startUpgrade(t, s, "")
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/upgrade", nil))
		if strings.Contains(rec.Body.String(), `"state":"restarting"`) {
			break
		}
	}
	body := post(t, s, "/api/upgrade/cancel", nil, nil, 409)
	if !strings.Contains(body, "too late") && !strings.Contains(body, "already over") {
		t.Fatalf("cancel: %s", body)
	}
	if u := waitUpgrade(t, s); u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
}

// bundle is a software file that says what it is the way an Infix
// bundle does: in its signature, which ends the file with its size.
func bundle(compatible, version string) []byte {
	sig := "signed\x00[update]\ncompatible=" + compatible + "\nversion=" + version + "\n\n[bundle]\nformat=verity\n\x00more"
	out := []byte(version + "\nthe rest of the bundle\n" + sig)
	return binary.BigEndian.AppendUint64(out, uint64(len(sig)))
}

// A file that says it is for another type of device is turned away
// before any device is sent it. One for the right type shows its
// version.
func TestUpgradeFileForAnotherType(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	start := func(file []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		mw.WriteField("type", "sim-8p")
		mw.WriteField("parallel", "2")
		f, _ := mw.CreateFormFile("file", "x.pkg")
		f.Write(file)
		mw.Close()
		req := httptest.NewRequest("POST", "/api/upgrade", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}
	if rec := start(bundle("sim-4p", "3.0")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "software for sim-4p, not for sim-8p") {
		t.Fatalf("a file for another type: %d %s", rec.Code, rec.Body)
	}
	if dev(n, "core1").Pieces() != 0 {
		t.Fatal("core1 was sent a file for another type")
	}
	if rec := start(bundle("sim-8p", "3.0")); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"version":"3.0"`) {
		t.Fatalf("a file for this type: %d %s", rec.Code, rec.Body)
	}
	if u := waitUpgrade(t, s); u.State != "done" || u.Devices[0].To != "3.0" {
		t.Fatalf("upgrade: %+v", u)
	}
}
