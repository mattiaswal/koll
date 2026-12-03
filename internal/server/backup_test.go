package server_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
)

// The backup holds the startup config of every device. A device that
// cannot be read is reported, and the rest are still there.
func TestBackup(t *testing.T) {
	s, n, ids := demo(t)

	// A VLAN that is applied but not saved is in running only, so it
	// must not show up in a backup of startup.
	post(t, s, "/api/vlan/apply", request(ids, "core1", "e5", "core1", "e6", 30), nil, 200)
	// dist2 stops accepting the password it was added with.
	dev(n, "dist2").Password = "changed"

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/backup", nil))
	if rec.Code != 200 || rec.Header().Get("X-Backup-Devices") != "6" || rec.Header().Get("X-Backup-Failed") != "1" {
		t.Fatalf("status %d, headers %v", rec.Code, rec.Header())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `filename="startup-config-`) {
		t.Fatalf("Content-Disposition %q", cd)
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(data)
	}
	if len(files) != 6 { // five devices and backup.txt
		t.Fatalf("zip has %d files: %v", len(files), zr.File)
	}
	core1 := files["core1.json"]
	if !strings.Contains(core1, `"name": "e5"`) || strings.Contains(core1, "br0") {
		t.Errorf("core1.json is not the startup config:\n%s", core1)
	}
	if _, ok := files["dist2.json"]; ok {
		t.Error("dist2 could not be read but has a file")
	}
	list := files["backup.txt"]
	if !strings.Contains(list, "FAILED  dist2") || !strings.Contains(list, "ok      core1") {
		t.Errorf("backup.txt:\n%s", list)
	}
}

// restore posts a backup zip, to compare or, with nodes, to write back.
func restore(t *testing.T, h http.Handler, zip []byte, nodes ...string) map[string]server.RestoreResult {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	f, _ := mw.CreateFormFile("file", "backup.zip")
	f.Write(zip)
	for _, n := range nodes {
		mw.WriteField("apply", "1")
		mw.WriteField("nodes", n)
	}
	mw.Close()
	req := httptest.NewRequest("POST", "/api/restore", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	var out struct{ Results []server.RestoreResult }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	by := map[string]server.RestoreResult{}
	for _, r := range out.Results {
		by[r.Label] = r
	}
	return by
}

// A backup can be written back. It is first compared with what the
// devices have, and only the devices picked are written to, in startup.
func TestRestore(t *testing.T) {
	s, n, ids := demo(t)
	// dist2 cannot be read, so the backup has no file for it.
	dev(n, "dist2").Password = "changed"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/api/backup", nil))
	backup := rec.Body.Bytes()
	dev(n, "dist2").Password = sim.Pass

	// core1 gets a VLAN that is saved, so its startup is no longer
	// what the backup holds.
	post(t, s, "/api/vlan/apply", request(ids, "core1", "e5", "core1", "e6", 30), nil, 200)
	post(t, s, "/api/save", map[string]any{"nodes": []string{ids["core1"]}}, nil, 200)

	got := restore(t, s, backup)
	if len(got) != 6 || got["core1"].Status != "differs" || got["core2"].Status != "same" || got["dist2"].Status != "missing" {
		t.Fatalf("compared: %+v", got)
	}
	if got["core1"].File != "core1.json" {
		t.Errorf("core1 is matched to %q", got["core1"].File)
	}

	got = restore(t, s, backup, ids["core1"])
	if len(got) != 1 || got["core1"].Status != "restored" {
		t.Fatalf("restored: %+v", got)
	}
	if got := restore(t, s, backup); got["core1"].Status != "same" {
		t.Fatalf("after the restore: %+v", got["core1"])
	}

	// Something that is no backup is refused.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	f, _ := mw.CreateFormFile("file", "x.zip")
	f.Write([]byte("not a zip"))
	mw.Close()
	req := httptest.NewRequest("POST", "/api/restore", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("not a zip: %d %s", rec.Code, rec.Body)
	}
}
