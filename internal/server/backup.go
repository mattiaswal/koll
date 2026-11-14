package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// backup sends a zip with the startup config of every device, one JSON
// file each, read in parallel. A device that cannot be read does not
// stop the others. It is listed in backup.txt in the zip and counted in
// the X-Backup-Failed header.
func (s *Server) backup(w http.ResponseWriter, r *http.Request) {
	devs := s.proj.Devices()
	if len(devs) == 0 {
		fail(w, http.StatusConflict, "there are no devices to back up")
		return
	}
	type result struct {
		name string
		data []byte
		err  error
	}
	results := make([]result, len(devs))
	var wg sync.WaitGroup
	for i, d := range devs {
		// The file is named after the hostname when the device has
		// been read, which is what people know it by.
		name := d.Address
		s.mu.Lock()
		if p := s.probes[d.ID]; p.info != nil && p.info.Hostname != "" {
			name = p.info.Hostname
		}
		s.mu.Unlock()
		results[i].name = name

		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			c := restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS)
			raw, err := c.Datastore(ctx, "startup")
			if err != nil {
				results[i].err = err
				return
			}
			// Indented, so two backups can be compared with diff.
			var pretty bytes.Buffer
			if json.Indent(&pretty, raw, "", "  ") != nil {
				pretty.Reset()
				pretty.Write(raw)
			}
			pretty.WriteByte('\n')
			results[i].data = pretty.Bytes()
		}()
	}
	wg.Wait()

	now := time.Now()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var list bytes.Buffer
	fmt.Fprintf(&list, "Startup configuration backup, %s\n\n", now.Format("2006-01-02 15:04:05 MST"))
	used := map[string]bool{}
	failed := 0
	for i, res := range results {
		if res.err != nil {
			failed++
			fmt.Fprintf(&list, "FAILED  %s (%s): %v\n", res.name, devs[i].Address, res.err)
			continue
		}
		file := unsafeName.ReplaceAllString(res.name, "_")
		if used[file] {
			// Two devices with the same hostname.
			file += "-" + devs[i].ID
		}
		used[file] = true
		file += ".json"
		f, err := zw.CreateHeader(&zip.FileHeader{Name: file, Method: zip.Deflate, Modified: now})
		if err == nil {
			_, err = f.Write(res.data)
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		fmt.Fprintf(&list, "ok      %s (%s): %s\n", res.name, devs[i].Address, file)
	}
	f, err := zw.CreateHeader(&zip.FileHeader{Name: "backup.txt", Method: zip.Deflate, Modified: now})
	if err == nil {
		_, err = f.Write(list.Bytes())
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="startup-config-%s.zip"`, now.Format("20060102-150405")))
	w.Header().Set("X-Backup-Devices", strconv.Itoa(len(devs)))
	w.Header().Set("X-Backup-Failed", strconv.Itoa(failed))
	w.Write(buf.Bytes())
}
