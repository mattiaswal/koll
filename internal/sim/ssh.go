package sim

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"
)

// startSSH gives the device an SSH server with a toy shell, enough to
// try the console against.
func (d *Device) startSSH() error {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return err
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			want := Pass
			if d.Password != "" {
				want = d.Password
			}
			if c.User() != User || string(pass) != want {
				return nil, fmt.Errorf("bad credentials")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	d.ssh = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.serveSSH(conn, cfg)
		}
	}()
	return nil
}

// SSHAddress is host:port of the device's SSH server.
func (d *Device) SSHAddress() string {
	return d.ssh.Addr().String()
}

// SSHAddr maps the RESTCONF address of a simulated device to its SSH
// server. The devices all share 127.0.0.1, so SSH cannot be on port 22.
func (n *Network) SSHAddr(address string) string {
	for _, d := range n.Devices {
		if d.srv != nil && d.Address() == address {
			return d.SSHAddress()
		}
	}
	return address
}

func (d *Device) serveSSH(conn net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		conn.Close()
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.UnknownChannelType, "sessions only")
			continue
		}
		ch, reqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for r := range reqs {
				switch r.Type {
				case "pty-req", "window-change":
					r.Reply(true, nil)
				case "shell":
					r.Reply(true, nil)
					go d.shell(ch)
				default:
					r.Reply(false, nil)
				}
			}
		}()
	}
}

// shell echoes what is typed and answers a few commands.
func (d *Device) shell(ch ssh.Channel) {
	defer ch.Close()
	prompt := fmt.Sprintf("%s@%s:/$ ", User, d.Name)
	fmt.Fprintf(ch, "Simulated device %s. Try hostname, show interfaces or exit.\r\n%s", d.Name, prompt)
	var line []byte
	buf := make([]byte, 256)
	for {
		n, err := ch.Read(buf)
		if err != nil {
			return
		}
		for _, b := range buf[:n] {
			switch {
			case b == '\r' || b == '\n':
				ch.Write([]byte("\r\n"))
				cmd := strings.TrimSpace(string(line))
				line = line[:0]
				switch cmd {
				case "":
				case "exit", "logout":
					ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
					return
				case "hostname":
					fmt.Fprintf(ch, "%s\r\n", d.Name)
				case "show interfaces":
					d.mu.Lock()
					for _, p := range d.Ports {
						st := "DOWN"
						if _, ok := d.peers[p]; ok {
							st = "UP"
						}
						fmt.Fprintf(ch, "%-8s %s\r\n", p, st)
					}
					d.mu.Unlock()
				default:
					fmt.Fprintf(ch, "%s: command not found\r\n", cmd)
				}
				ch.Write([]byte(prompt))
			case b == 0x7f || b == 0x08:
				if len(line) > 0 {
					line = line[:len(line)-1]
					ch.Write([]byte("\b \b"))
				}
			case b == 0x03:
				line = line[:0]
				ch.Write([]byte("^C\r\n" + prompt))
			case b == 0x04:
				if len(line) == 0 {
					return
				}
			case b >= 0x20:
				line = append(line, b)
				ch.Write([]byte{b})
			}
		}
	}
}
