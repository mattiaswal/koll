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

// A login is not given to another address than the one it was saved
// for, and a vault with settings Koll never wrote is not tried.
func TestVaultIsBoundToAddress(t *testing.T) {
	KDFTime, KDFMemory = 1, 64
	path := filepath.Join(t.TempDir(), "net.json")
	p, _ := Open(path)
	p.Add(Device{Address: "10.0.0.1", Username: "admin", Password: "s3cret"})
	if err := p.SetPassword("open sesame"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)

	moved := bytes.Replace(raw, []byte(`"10.0.0.1"`), []byte(`"10.6.6.6"`), 1)
	os.WriteFile(path, moved, 0o600)
	p, _ = Open(path)
	if _, err := p.Unlock("open sesame"); err == nil || err == ErrWrongPassword {
		t.Fatalf("a login for 10.0.0.1 was given to 10.6.6.6: %v", err)
	}
	if d := p.Devices()[0]; d.Username != "" || !p.Sealed() {
		t.Fatalf("unlocked all the same: %+v", d)
	}

	for _, bad := range []string{`"threads": 0`, `"memory": 4000000000`, `"time": 0`} {
		field := bad[:bytes.IndexByte([]byte(bad), ':')]
		i := bytes.Index(raw, []byte(field))
		j := i + bytes.IndexByte(raw[i:], ',')
		os.WriteFile(path, append(append(append([]byte{}, raw[:i]...), bad...), raw[j:]...), 0o600)
		p, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Unlock("open sesame"); err == nil || err == ErrWrongPassword {
			t.Fatalf("%s: %v", bad, err)
		}
	}

	os.WriteFile(path, raw, 0o600)
	p, _ = Open(path)
	if got, err := p.Unlock("open sesame"); err != nil || len(got) != 1 {
		t.Fatalf("the file as it was: %v, %v", got, err)
	}
}
