package project

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/argon2"
)

// vault is the logins of the devices as they are in the file: a JSON
// object of device ID to user and password, sealed with AES-256-GCM.
// The key is made from the project password with Argon2id. What it
// costs to make is written along, so that it can be raised later
// without old files becoming unreadable.
type vault struct {
	KDF     string `json:"kdf"`
	Time    uint32 `json:"time"`
	Memory  uint32 `json:"memory"` // KiB
	Threads uint8  `json:"threads"`
	Salt    []byte `json:"salt"`
	Nonce   []byte `json:"nonce"`
	Data    []byte `json:"data"`
}

type login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ErrWrongPassword is for a project password that does not open the
// logins.
var ErrWrongPassword = errors.New("wrong project password")

// Cost of making the key, as RFC 9106 recommends where memory is not
// short. Tests lower it.
var (
	KDFTime   uint32 = 3
	KDFMemory uint32 = 64 * 1024
)

func (v *vault) derive(password string) []byte {
	return argon2.IDKey([]byte(password), v.Salt, v.Time, v.Memory, v.Threads, 32)
}

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// seal puts the logins the devices have now in the vault, under a new
// nonce. The caller holds p.mu and has made sure there is a key.
func (p *Project) seal() error {
	logins := map[string]login{}
	for _, d := range p.data.Devices {
		if d.Username != "" {
			logins[d.ID] = login{d.Username, d.Password}
		}
	}
	plain, err := json.Marshal(logins)
	if err != nil {
		return err
	}
	a, err := gcm(p.key)
	if err != nil {
		return err
	}
	v := p.data.Logins
	v.Nonce = make([]byte, a.NonceSize())
	if _, err := rand.Read(v.Nonce); err != nil {
		return err
	}
	v.Data = a.Seal(nil, v.Nonce, plain, nil)
	return nil
}

// Name is what the project is called: its file without the directory
// and the ending. Empty for a project that is not kept in a file.
func (p *Project) Name() string {
	if p.path == "" {
		return ""
	}
	base := filepath.Base(p.path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// Protected says whether the project has a password.
func (p *Project) Protected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.data.Logins != nil
}

// Sealed says whether the project has a password that has not been
// given yet. The logins in the file can then not be read, and new ones
// are not saved.
func (p *Project) Sealed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.data.Logins != nil && p.key == nil
}

// Unlock opens the logins in the file with the project password and
// gives them to the devices. A device that has been logged in to by
// hand since the start keeps that login. It returns the devices that
// got one.
func (p *Project) Unlock(password string) ([]Device, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.data.Logins
	if v == nil {
		return nil, errors.New("the project has no password")
	}
	if v.KDF != "argon2id" {
		return nil, errors.New("the logins in the project file are from a newer version")
	}
	key := v.derive(password)
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	plain, err := a.Open(nil, v.Nonce, v.Data, nil)
	if err != nil {
		return nil, ErrWrongPassword
	}
	var logins map[string]login
	if err := json.Unmarshal(plain, &logins); err != nil {
		return nil, err
	}
	p.key = key
	var got []Device
	for i := range p.data.Devices {
		d := &p.data.Devices[i]
		if l, ok := logins[d.ID]; ok && d.Username == "" {
			d.Username, d.Password = l.Username, l.Password
			got = append(got, *d)
		}
	}
	// The ones logged in to by hand are saved from here on.
	return got, p.save()
}

// SetPassword gives the project a password, or another one, and saves
// the logins the devices have now under it. An empty password takes
// the password away, and the logins out of the file. When the project
// is sealed, the logins in the file are lost either way: this is the
// way on for one whose password is forgotten.
func (p *Project) SetPassword(password string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.path == "" {
		return errors.New("this project is not kept in a file, so there is nowhere to save logins")
	}
	if password == "" {
		p.data.Logins, p.key = nil, nil
		return p.save()
	}
	v := &vault{KDF: "argon2id", Time: KDFTime, Memory: KDFMemory, Threads: 4, Salt: make([]byte, 16)}
	if _, err := rand.Read(v.Salt); err != nil {
		return err
	}
	old, oldKey := p.data.Logins, p.key
	p.data.Logins, p.key = v, v.derive(password)
	if err := p.save(); err != nil {
		p.data.Logins, p.key = old, oldKey
		return err
	}
	return nil
}
