package project

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// With a project password the logins are in the file, where they
// cannot be read, and come back with the password.
func TestPassword(t *testing.T) {
	KDFTime, KDFMemory = 1, 64
	path := filepath.Join(t.TempDir(), "net.json")
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := p.Add(Device{Address: "a", Username: "admin", Password: "s3cret-a"})
	b, _ := p.Add(Device{Address: "b"})
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte("s3cret")) || bytes.Contains(raw, []byte("admin")) {
		t.Fatalf("a login in the file of a project without a password:\n%s", raw)
	}
	if p.Protected() || p.Name() != "net" {
		t.Fatalf("protected %v, name %q", p.Protected(), p.Name())
	}
	if err := p.SetPassword("open sesame"); err != nil {
		t.Fatal(err)
	}
	// A login given later is saved too.
	if err := p.SetLogin(b.ID, "admin", "s3cret-b"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("s3cret")) || bytes.Contains(raw, []byte("sesame")) {
		t.Fatalf("readable in the file:\n%s", raw)
	}

	p, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Sealed() {
		t.Fatal("not sealed after a start")
	}
	if d, _ := p.Device(a.ID); d.Username != "" {
		t.Fatal("a login before the password was given")
	}
	// Saving while sealed leaves the logins in the file alone.
	if err := p.SetLayout(map[string]Pos{a.ID: {1, 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Unlock("wrong"); err != ErrWrongPassword {
		t.Fatalf("a wrong password: %v", err)
	}
	// One logged in to by hand in the meantime keeps that login.
	p.SetLogin(b.ID, "admin", "newer")
	got, err := p.Unlock("open sesame")
	if err != nil || len(got) != 1 || got[0].ID != a.ID || got[0].Password != "s3cret-a" {
		t.Fatalf("unlocked: %+v, %v", got, err)
	}
	if d, _ := p.Device(b.ID); d.Password != "newer" {
		t.Fatalf("b has %q", d.Password)
	}

	// Without the password the logins are gone from the file.
	if err := p.SetPassword(""); err != nil {
		t.Fatal(err)
	}
	if p, _ = Open(path); p.Protected() {
		t.Fatal("still protected")
	}
}
