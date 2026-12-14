// Package project holds the device inventory and map layout, and saves
// them to a JSON file. With a project password the logins of the
// devices are saved there too, encrypted, see vault.go.
package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
)

type Device struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	// Username and Password are what the user logged in with. They
	// are kept in memory for as long as the tool runs. They are
	// written to the file only encrypted, and only when the project
	// has a password.
	Username  string `json:"-"`
	Password  string `json:"-"`
	VerifyTLS bool   `json:"verifyTls,omitempty"`
	// SSHHostKey is the device's SSH host key as first seen by the
	// console, in authorized_keys format.
	SSHHostKey string `json:"sshHostKey,omitempty"`
	// TLSCert is the SHA-256 fingerprint of the certificate the device
	// showed the first time it was read. It has to show the same one
	// after that.
	TLSCert string `json:"tlsCert,omitempty"`
}

type Pos struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type Project struct {
	mu   sync.Mutex
	path string // empty keeps the project in memory only
	// key is what the logins are encrypted with, made from the
	// project password. Nil for a project without one, and for one
	// that has not been unlocked.
	key []byte

	data struct {
		NextID  int            `json:"nextId"`
		Devices []Device       `json:"devices"`
		Layout  map[string]Pos `json:"layout,omitempty"`
		// Logins is the logins of the devices, encrypted. It is
		// there when the project has a password.
		Logins *vault `json:"logins,omitempty"`
	}
}

// Open loads the project at path. A missing file gives an empty project
// that is created on first save. An empty path never touches disk.
func Open(path string) (*Project, error) {
	p := &Project{path: path}
	p.data.NextID = 1
	if path == "" {
		return p, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &p.data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// A file from before logins were asked for holds them. Write it
	// again without.
	var old struct {
		Devices []map[string]json.RawMessage `json:"devices"`
	}
	json.Unmarshal(raw, &old)
	for _, d := range old.Devices {
		if d["username"] != nil || d["password"] != nil {
			return p, p.save()
		}
	}
	return p, nil
}

// Create makes a new, empty project at path and writes its file. It
// fails with os.ErrExist when there is a file there.
func Create(path string) (*Project, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	p := &Project{path: path}
	p.data.NextID = 1
	return p, p.save()
}

// Peek reads what a list of projects says about the one at path,
// without opening it: whether it has a password, and how many devices
// are in it. A file that is not a project gives an error.
func Peek(path string) (protected bool, devices int, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, 0, err
	}
	var data struct {
		NextID  *int              `json:"nextId"`
		Devices []json.RawMessage `json:"devices"`
		Logins  json.RawMessage   `json:"logins"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return false, 0, err
	}
	if data.NextID == nil {
		return false, 0, fmt.Errorf("%s is not a project", path)
	}
	return data.Logins != nil, len(data.Devices), nil
}

func (p *Project) save() error {
	if p.path == "" {
		return nil
	}
	if p.key != nil {
		if err := p.seal(); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(&p.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}

func (p *Project) Devices() []Device {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Device(nil), p.data.Devices...)
}

func (p *Project) Device(id string) (Device, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.data.Devices {
		if d.ID == id {
			return d, true
		}
	}
	return Device{}, false
}

// Add stores a new device and returns it with its ID set.
func (p *Project) Add(d Device) (Device, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.data.Devices {
		if e.Address == d.Address {
			return Device{}, fmt.Errorf("%s is already in the project", d.Address)
		}
	}
	d.ID = fmt.Sprintf("d%d", p.data.NextID)
	p.data.NextID++
	p.data.Devices = append(p.data.Devices, d)
	return d, p.save()
}

// SetLogin gives a device the login to use from now on. It is saved
// when the project has a password and is unlocked.
func (p *Project) SetLogin(id, username, password string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.data.Devices {
		if p.data.Devices[i].ID == id {
			p.data.Devices[i].Username, p.data.Devices[i].Password = username, password
		}
	}
	if p.key == nil {
		return nil
	}
	return p.save()
}

// SetTLSCert records the certificate of a device, if none is recorded.
func (p *Project) SetTLSCert(id, fingerprint string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.data.Devices {
		if p.data.Devices[i].ID == id {
			if p.data.Devices[i].TLSCert != "" {
				return nil
			}
			p.data.Devices[i].TLSCert = fingerprint
			return p.save()
		}
	}
	return fmt.Errorf("no device %s", id)
}

// SetSSHHostKey records the SSH host key of a device.
func (p *Project) SetSSHHostKey(id, key string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.data.Devices {
		if p.data.Devices[i].ID == id {
			p.data.Devices[i].SSHHostKey = key
			return p.save()
		}
	}
	return fmt.Errorf("no device %s", id)
}

func (p *Project) Remove(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, d := range p.data.Devices {
		if d.ID == id {
			p.data.Devices = append(p.data.Devices[:i], p.data.Devices[i+1:]...)
			delete(p.data.Layout, id)
			return p.save()
		}
	}
	return fmt.Errorf("no device %s", id)
}

func (p *Project) Layout() map[string]Pos {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]Pos, len(p.data.Layout))
	for k, v := range p.data.Layout {
		out[k] = v
	}
	return out
}

// SetLayout merges positions into the stored layout.
func (p *Project) SetLayout(pos map[string]Pos) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.data.Layout == nil {
		p.data.Layout = map[string]Pos{}
	}
	for k, v := range pos {
		p.data.Layout[k] = v
	}
	return p.save()
}
