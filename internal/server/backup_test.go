package server_test

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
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
