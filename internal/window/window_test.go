//go:build unix

package window

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The second one that is started is told where the first one is.
func TestSingle(t *testing.T) {
	file := filepath.Join(t.TempDir(), "running")
	say, running, err := Single(file)
	if err != nil || running != "" || say == nil {
		t.Fatalf("the first: %q, %v", running, err)
	}
	say("http://127.0.0.1:1234")
	if _, running, err = Single(file); err != nil || running != "http://127.0.0.1:1234" {
		t.Fatalf("the second: %q, %v", running, err)
	}
	// The first one is gone. What it wrote must not be taken for a
	// tool that runs.
	held.Close()
	if _, running, err = Single(file); err != nil || running != "" {
		t.Fatalf("after the first: %q, %v", running, err)
	}
}

// The window is asked for as an app, apart from the user's own
// browser, and as a private one that keeps no passwords.
func TestOpen(t *testing.T) {
	dir := t.TempDir()
	browser := filepath.Join(dir, "browser")
	os.WriteFile(browser, []byte("#!/bin/sh\necho \"$@\" > "+dir+"/args\n"), 0o700)
	cmd, err := Open(browser, "http://127.0.0.1:1234", dir+"/profile")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	raw, _ := os.ReadFile(dir + "/args")
	for _, want := range []string{"--app=http://127.0.0.1:1234", "--user-data-dir=" + dir + "/profile", "--incognito"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("no %s in %s", want, raw)
		}
	}
	if _, err := Find(browser); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(dir + "/none"); err == nil {
		t.Fatal("found a browser that is not there")
	}
}
