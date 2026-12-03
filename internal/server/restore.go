package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
)

// RestoreResult is one device in a restore. Status is differs or same
// for a device whose file was compared with what it has, missing for
// one the backup has no file for, and restored or failed for one that
// was written to.
type RestoreResult struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	File   string `json:"file,omitempty"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// A line of backup.txt for a device that was read.
var backupLine = regexp.MustCompile(`^ok\s+(.+) \((.+)\): (\S+)$`)

// restoreMax is the most a backup may be. Configs are small.
const restoreMax = 64 << 20

// backupFiles reads a zip made by backup: the config files by name, and
// which file belongs to which device, by address and by hostname.
func backupFiles(raw []byte) (files map[string][]byte, byAddr, byName map[string]string, err error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, nil, nil, err
	}
	files, byAddr, byName = map[string][]byte{}, map[string]string{}, map[string]string{}
	left := int64(restoreMax)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return nil, nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(rc, left+1))
		rc.Close()
		if err != nil {
			return nil, nil, nil, err
		}
		if left -= int64(len(data)); left < 0 {
			return nil, nil, nil, io.ErrShortBuffer
		}
		files[f.Name] = data
	}
	for _, line := range strings.Split(string(files["backup.txt"]), "\n") {
		if m := backupLine.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			byName[m[1]], byAddr[m[2]] = m[3], m[3]
		}
	}
	delete(files, "backup.txt")
	return files, byAddr, byName, nil
}

// sameJSON says whether two documents hold the same, whatever the
// order of members and the spacing.
func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// restore takes a zip made by backup and writes the configs in it back
// to the startup datastore of the devices they came from. It is a
// multipart form with the zip as file. Without more, nothing is
// written: the answer says which devices the backup has a file for and
// whether it differs from what the device has. With apply set, the
// devices named in nodes are written to.
//
// A device is matched to its file by its address, as listed in the
// backup, and else by its hostname. Only startup is written. Running is
// left alone, so nothing changes until the device restarts, and a
// config that would cut the device off does not do so under the user's
// feet.
func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, restoreMax)
	if err := r.ParseMultipartForm(restoreMax); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, "a backup file is required")
		return
	}
	raw, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	files, byAddr, byName, err := backupFiles(raw)
	if err != nil {
		fail(w, http.StatusBadRequest, "that is not a backup made here: "+err.Error())
		return
	}
	apply := r.FormValue("apply") != ""
	nodes := r.Form["nodes"]

	devs := s.proj.Devices()
	results := make([]RestoreResult, 0, len(devs))
	var wg sync.WaitGroup
	for _, d := range devs {
		if apply && !slices.Contains(nodes, d.ID) {
			continue
		}
		s.mu.Lock()
		label := labelOf(d, s.probes[d.ID].info)
		s.mu.Unlock()
		results = append(results, RestoreResult{ID: d.ID, Label: label, Status: "missing"})
		res := &results[len(results)-1]
		for _, name := range []string{byAddr[d.Address], byName[label], unsafeName.ReplaceAllString(label, "_") + ".json"} {
			if files[name] != nil {
				res.File = name
				break
			}
		}
		if res.File == "" {
			continue
		}
		data := files[res.File]
		if !json.Valid(data) {
			res.Status, res.Error = "failed", "the file is not JSON"
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(writing(r), 40*time.Second)
			defer cancel()
			c := restconf.New(d.Address, d.Username, d.Password, d.VerifyTLS)
			if apply {
				res.Status = "restored"
				if err := c.Put(ctx, "/ds/ietf-datastores:startup", json.RawMessage(data)); err != nil {
					res.Status, res.Error = "failed", err.Error()
				}
				return
			}
			now, err := c.Datastore(ctx, "startup")
			switch {
			case err != nil:
				res.Status, res.Error = "failed", err.Error()
			case sameJSON(now, data):
				res.Status = "same"
			default:
				res.Status = "differs"
			}
		}()
	}
	wg.Wait()
	if !apply {
		reply(w, map[string]any{"results": results})
		return
	}
	s.ProbeAll(writing(r))
	reply(w, map[string]any{"results": results, "topology": s.topology()})
}
