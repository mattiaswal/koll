// Package qemu runs a small network of real Infix virtual machines, to
// try the tool against the real thing without hardware.
//
// Each VM boots the kernel and root filesystem of an Infix x86_64 image
// directly, the way Infix's own test setup does. Ports between VMs are
// QEMU UDP sockets, which need no privileges. One extra port per VM,
// named mgmt, sits on a host bridge so the tool can reach the VM.
//
// Two of the VMs also have a radio and a wifi link between them. The
// radios are those of mac80211_hwsim, and the air is a QEMU multicast
// socket, as in Infix's own tests, see doc/test-arch.md in Infix. Each
// radio has a port of the same name on the socket. Infix carries what
// the radio sends over that port, so radios on the same socket hear
// each other.
package qemu

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
)

const (
	User = "admin"
	Pass = "admin" // what a factory fresh Infix has under QEMU
)

type Config struct {
	// Image is the directory of an unpacked Infix x86_64 release, with
	// bzImage and rootfs.squashfs in it.
	Image string
	// Bridge is the host bridge for the management ports. QEMU's
	// bridge helper has to allow it, see /etc/qemu/bridge.conf.
	Bridge string
	// FirstHost is the last octet of the first VM's address in the
	// bridge's network. The VMs count up from there.
	FirstHost int
	// BasePort is the first of the UDP ports used for the links.
	BasePort int
	// Memory per VM, as QEMU takes it.
	Memory string
}

func (c *Config) defaults() {
	if c.Bridge == "" {
		c.Bridge = "virbr0"
	}
	if c.FirstHost == 0 {
		c.FirstHost = 201
	}
	if c.BasePort == 0 {
		c.BasePort = 21000
	}
	if c.Memory == "" {
		c.Memory = "448M"
	}
}

// link joins port ap of switch a to port bp of switch b.
type link struct {
	a, ap, b, bp string
}

// The network: a ring of four with access switches chained off it, so a
// VLAN between two access switches has several switches to cross.
//
//	core1 ---- core2
//	  |          |
//	dist1 ---- dist2
//	  |          |
//	access1    access2
//	  |          |
//	access3    access4
//	  |          :
//	access5 . . .:    wifi
//
// The two ends of the chains have a wifi link between them, access4 as
// access point and access5 as station.
var (
	names = []string{"core1", "core2", "dist1", "dist2", "access1", "access2", "access3", "access4", "access5"}
	links = []link{
		{"core1", "e1", "core2", "e1"},
		{"core2", "e2", "dist2", "e1"},
		{"dist2", "e2", "dist1", "e2"},
		{"dist1", "e1", "core1", "e2"},
		{"dist1", "e3", "access1", "e1"},
		{"dist2", "e3", "access2", "e1"},
		{"access1", "e2", "access3", "e1"},
		{"access3", "e2", "access5", "e1"},
		{"access2", "e2", "access4", "e1"},
	}
)

const ports = 8 // e1..e8 on every switch

// The wifi link.
const (
	wifiAP      = "access4"
	wifiStation = "access5"
	wifiSSID    = "koll-backhaul"
	wifiSecret  = "koll-backhaul-secret"
	// The group the radios are in. The port is one after the last
	// of the links.
	wifiGroup = "239.255.0.1"
)

func hasRadio(name string) bool { return name == wifiAP || name == wifiStation }

type VM struct {
	Name    string
	Address string // IPv4 address of the mgmt port

	index int
	cmd   *exec.Cmd
	done  chan struct{}
}

type Lab struct {
	VMs []*VM
	dir string
}

// Start boots all VMs and returns when every one of them answers
// RESTCONF on its management address. Close must be called to stop
// them.
func Start(ctx context.Context, cfg Config) (*Lab, error) {
	cfg.defaults()
	img, err := findImage(cfg.Image)
	if err != nil {
		return nil, err
	}

	prefix, bits, err := bridgeNet(cfg.Bridge)
	if err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		return nil, err
	}

	// Two of these networks at once would share addresses on the
	// bridge and ports on the host, and break each other. QEMU binds
	// the link ports so that a second one gets them too, so look first.
	for i := 0; i < 2*len(links); i++ {
		c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: cfg.BasePort + i})
		if err != nil {
			return nil, fmt.Errorf("UDP port %d is in use. Is another koll -qemu running? Only one can run at a time", cfg.BasePort+i)
		}
		c.Close()
	}

	dir, err := os.MkdirTemp("", "koll-qemu-")
	if err != nil {
		return nil, err
	}
	lab := &Lab{dir: dir}

	// Each link gets two UDP ports, one per end.
	type end struct{ local, peer int }
	wired := map[string]end{}
	for i, l := range links {
		p := cfg.BasePort + 2*i
		wired[l.a+"/"+l.ap] = end{p, p + 1}
		wired[l.b+"/"+l.bp] = end{p + 1, p}
	}

	for i, name := range names {
		vm := &VM{Name: name, index: i + 1, done: make(chan struct{})}
		vm.Address = fmt.Sprintf("%s%d", prefix, cfg.FirstHost+i)
		lab.VMs = append(lab.VMs, vm)

		boot, err := img.boot(dir, name, cfg.Memory)
		if err != nil {
			lab.Close()
			return nil, err
		}

		// The mactab names the interfaces in the guest by MAC address.
		var mactab bytes.Buffer
		mac := func(port int) string { return fmt.Sprintf("02:c0:f1:%02x:00:%02x", vm.index, port) }
		fmt.Fprintf(&mactab, "mgmt\t%s\n", mac(0x80))
		args := append(boot,
			"-nodefaults", "-display", "none",
			"-serial", "unix:"+filepath.Join(dir, name+".console")+",server=on,wait=off",
			"-monitor", "unix:"+filepath.Join(dir, name+".monitor")+",server=on,wait=off",
			"-fw_cfg", "name=opt/mactab,file="+filepath.Join(dir, name+".mactab"),
			"-fw_cfg", "name=opt/hostname,string="+name,
			"-device", "i6300esb", "-rtc", "base=utc,clock=host",
			"-netdev", "bridge,id=mgmt,br="+cfg.Bridge,
			"-device", "virtio-net-pci,id=mgmt,netdev=mgmt,mac="+mac(0x80),
		)
		for p := 1; p <= ports; p++ {
			port := fmt.Sprintf("e%d", p)
			fmt.Fprintf(&mactab, "%s\t%s\n", port, mac(p))
			nic := fmt.Sprintf("virtio-net-pci,id=%s,mac=%s", port, mac(p))
			if e, ok := wired[name+"/"+port]; ok {
				args = append(args, "-netdev", fmt.Sprintf("socket,id=n%s,udp=127.0.0.1:%d,localaddr=127.0.0.1:%d", port, e.peer, e.local))
				nic += ",netdev=n" + port
			}
			args = append(args, "-device", nic)
		}
		if hasRadio(name) {
			// The guest makes as many radios as it is told, and
			// pairs radio0 with the port of that name.
			fmt.Fprintf(&mactab, "radio0\t%s\n", mac(0x90))
			args = append(args,
				"-fw_cfg", "name=opt/wifi,string=1",
				"-netdev", fmt.Sprintf("socket,id=radio0,mcast=%s:%d,localaddr=127.0.0.1", wifiGroup, cfg.BasePort+2*len(links)),
				"-device", "virtio-net-pci,netdev=radio0,mac="+mac(0x90),
			)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".mactab"), mactab.Bytes(), 0o600); err != nil {
			lab.Close()
			return nil, err
		}

		logf, err := os.Create(filepath.Join(dir, name+".qemu.log"))
		if err != nil {
			lab.Close()
			return nil, err
		}
		vm.cmd = exec.Command("qemu-system-x86_64", args...)
		vm.cmd.Stdout, vm.cmd.Stderr = logf, logf
		// The VMs must not outlive the tool, however it ends.
		vm.cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		err = vm.cmd.Start()
		logf.Close()
		if err != nil {
			lab.Close()
			return nil, err
		}
		go func() {
			vm.cmd.Wait()
			close(vm.done)
		}()
	}

	// Bring every VM to the point where the tool can reach it. They
	// boot in parallel, so this takes about as long as one boot.
	errs := make([]error, len(lab.VMs))
	var wg sync.WaitGroup
	for i, vm := range lab.VMs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := lab.provision(ctx, vm, bits); err != nil {
				errs[i] = fmt.Errorf("%s: %w (see %s)", vm.Name, err, filepath.Join(dir, vm.Name+"*.log"))
				return
			}
			log.Printf("qemu: %s is up at %s", vm.Name, vm.Address)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			// The directory is kept, for the logs.
			lab.stop()
			return nil, err
		}
	}
	// The network is just as good to try the tool on without it.
	if err := lab.wifi(ctx); err != nil {
		log.Printf("qemu: no wifi link between %s and %s: %v", wifiAP, wifiStation, err)
	} else {
		log.Printf("qemu: %s and %s have a wifi link, %s", wifiAP, wifiStation, wifiSSID)
	}
	return lab, nil
}

// wifi sets the wifi link up, an access point on one VM and a station
// on the other, and waits for the station to get on. The config is what
// Infix's own wifi tests use, see test/infamy/wifi.py in Infix.
func (l *Lab) wifi(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	type obj = map[string]any
	config := func(vm *VM, radio, mode obj, ip string) error {
		c := restconf.New(vm.Address, User, Pass, false)
		steps := []struct {
			what, path string
			body       obj
		}{
			// The port that stands in for the air is a wire between
			// the two as far as LLDP can tell, and the tool would draw
			// it and run VLANs over it. A real radio has no such port.
			{"LLDP on the port of the radio", "/data/ieee802-dot1ab-lldp:lldp", obj{"ieee802-dot1ab-lldp:lldp": obj{"port": []obj{{
				"name": "radio0", "dest-mac-address": "01:80:C2:00:00:0E", "admin-status": "disabled",
			}}}}},
			{"the radio", "/data/ietf-hardware:hardware", obj{"ietf-hardware:hardware": obj{
				"infix-hardware:wifi": obj{"country-code": "SE"},
				"component": []obj{{
					"name": "radio0", "class": "infix-hardware:wifi", "infix-hardware:wifi-radio": radio,
				}},
			}}},
			{"the secret", "/data/ietf-keystore:keystore", obj{"ietf-keystore:keystore": obj{"symmetric-keys": obj{"symmetric-key": []obj{{
				"name":                    "wifi",
				"key-format":              "infix-crypto-types:passphrase-key-format",
				"cleartext-symmetric-key": base64.StdEncoding.EncodeToString([]byte(wifiSecret)),
			}}}}}},
			{"the interface", "/data/ietf-interfaces:interfaces", obj{"ietf-interfaces:interfaces": obj{"interface": []obj{{
				"name": "wifi0", "type": "infix-if-type:wifi", "enabled": true,
				"infix-interfaces:wifi": mode,
				"ietf-ip:ipv4":          obj{"address": []obj{{"ip": ip, "prefix-length": 30}}},
			}}}}},
		}
		for _, st := range steps {
			if err := c.Patch(ctx, st.path, st.body); err != nil {
				return fmt.Errorf("%s: %s: %w", vm.Name, st.what, err)
			}
		}
		return nil
	}
	vms := map[string]*VM{}
	for _, vm := range l.VMs {
		vms[vm.Name] = vm
	}
	ap, sta := vms[wifiAP], vms[wifiStation]
	if err := config(ap, obj{"band": "2.4GHz", "channel": 1}, obj{"radio": "radio0", "access-point": obj{
		"ssid": wifiSSID, "security": obj{"mode": "wpa3-personal", "secret": "wifi"},
	}}, "10.0.99.1"); err != nil {
		return err
	}
	if err := config(sta, obj{}, obj{"radio": "radio0", "station": obj{
		"ssid": wifiSSID, "security": obj{"mode": "auto", "secret": "wifi"},
	}}, "10.0.99.2"); err != nil {
		return err
	}
	// A station says how strong its access point is only when it is
	// on it.
	c := restconf.New(sta.Address, User, Pass, false)
	for {
		// Infix answers with the whole path down to the interface, and
		// RFC 8040 says the list entry alone. Either will do.
		var raw json.RawMessage
		if err := c.GetOper(ctx, "ietf-interfaces:interfaces/interface=wifi0", &raw); err == nil && strings.Contains(string(raw), `"signal-strength"`) {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not get on %s", sta.Name, wifiSSID)
		case <-time.After(2 * time.Second):
		}
	}
	// Saved, as the management address is.
	for _, vm := range []*VM{ap, sta} {
		if err := restconf.New(vm.Address, User, Pass, false).CopyDatastore(ctx, "running", "startup"); err != nil {
			return fmt.Errorf("%s: saving: %w", vm.Name, err)
		}
	}
	return nil
}

// Close stops the VMs and removes their files.
func (l *Lab) Close() {
	l.stop()
	os.RemoveAll(l.dir)
}

func (l *Lab) stop() {
	for _, vm := range l.VMs {
		if vm.cmd != nil && vm.cmd.Process != nil {
			vm.cmd.Process.Kill()
		}
	}
	for _, vm := range l.VMs {
		if vm.cmd != nil && vm.cmd.Process != nil {
			<-vm.done
		}
	}
}

// provision gives the VM its management address and waits for it to
// answer on it. A factory fresh Infix has no IPv4 address anywhere, so
// the first contact has to go through the serial console. From there
// the address is set through the VM's own RESTCONF, like any other
// configuration.
func (l *Lab) provision(ctx context.Context, vm *VM, bits int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Ports with nothing plugged in should have no link.
	if err := l.unplug(vm); err != nil {
		return fmt.Errorf("monitor: %w", err)
	}

	con, err := l.dial(ctx, vm, "console")
	if err != nil {
		return fmt.Errorf("console: %w", err)
	}
	defer con.Close()
	c := &console{conn: con, rd: bufio.NewReader(con), fatal: "Kernel panic"}
	// What the VM prints is kept, to have something to read when it
	// does not come up.
	if f, err := os.Create(filepath.Join(l.dir, vm.Name+".log")); err == nil {
		defer f.Close()
		c.log = f
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-vm.done:
		}
		con.Close()
	}()

	if err := c.expect("login:", "\r", 4*time.Minute); err != nil {
		return fmt.Errorf("waiting for the login prompt: %w", err)
	}
	c.send(User + "\r")
	if err := c.expect("assword:", "", 30*time.Second); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	c.send(Pass + "\r")
	if err := c.expect("$ ", "", 30*time.Second); err != nil {
		return fmt.Errorf("login: %w", err)
	}

	body := fmt.Sprintf(`{"ietf-interfaces:interfaces":{"interface":[{"name":"mgmt","ietf-ip:ipv4":{"address":[{"ip":"%s","prefix-length":%d}]}}]}}`, vm.Address, bits)
	set := fmt.Sprintf(`curl -sk -o /dev/null -w 'status=%%{http_code}=' -u %s:%s -X PATCH -H 'Content-Type: application/yang-data+json' -d '%s' https://127.0.0.1/restconf/data/ietf-interfaces:interfaces`, User, Pass, body)
	// RESTCONF comes up a little after the login prompt.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		c.send(set + "\r")
		err := c.expect("status=204=", "", 30*time.Second)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("setting the management address: %w", err)
		}
		time.Sleep(3 * time.Second)
	}
	// Saved, so the address is still there after a restart, such as
	// the one an upgrade does.
	c.send("copy running-config startup-config; echo saved=$?=\r")
	if err := c.expect("saved=0=", "", 30*time.Second); err != nil {
		return fmt.Errorf("saving the management address: %w", err)
	}
	c.send("exit\r")

	hc := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	for {
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://"+vm.Address+"/restconf/data/ietf-system:system/hostname", nil)
		req.SetBasicAuth(User, Pass)
		if resp, err := hc.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no answer on %s", vm.Address)
		case <-vm.done:
			return fmt.Errorf("QEMU exited")
		case <-time.After(time.Second):
		}
	}
}

// dial connects to one of the VM's unix sockets, which QEMU creates a
// moment after it starts.
func (l *Lab) dial(ctx context.Context, vm *VM, what string) (net.Conn, error) {
	path := filepath.Join(l.dir, vm.Name+"."+what)
	for {
		conn, err := net.Dial("unix", path)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-vm.done:
			return nil, fmt.Errorf("QEMU exited")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// unplug takes the link down on the ports that are not wired to
// anything, through the QEMU monitor.
func (l *Lab) unplug(vm *VM) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mon, err := l.dial(ctx, vm, "monitor")
	if err != nil {
		return err
	}
	defer mon.Close()
	used := map[string]bool{}
	for _, ln := range links {
		if ln.a == vm.Name {
			used[ln.ap] = true
		}
		if ln.b == vm.Name {
			used[ln.bp] = true
		}
	}
	c := &console{conn: mon, rd: bufio.NewReader(mon)}
	if err := c.expect("(qemu) ", "", 10*time.Second); err != nil {
		return err
	}
	for p := 1; p <= ports; p++ {
		port := fmt.Sprintf("e%d", p)
		if used[port] {
			continue
		}
		c.send("set_link " + port + " off\n")
		if err := c.expect("(qemu) ", "", 10*time.Second); err != nil {
			return err
		}
	}
	return nil
}

// console reads and writes a text session.
type console struct {
	conn net.Conn
	rd   *bufio.Reader
	seen []byte
	log  io.Writer
	// fatal is output that means there is no point in waiting on.
	fatal string
}

func (c *console) send(s string) {
	c.conn.Write([]byte(s))
}

// expect reads until want shows up in the output. With poke set, it is
// sent every few seconds, to wake a console that waits for a key.
func (c *console) expect(want, poke string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 4096)
	for {
		if i := bytes.Index(c.seen, []byte(want)); i >= 0 {
			c.seen = c.seen[i+len(want):]
			return nil
		}
		if time.Now().After(deadline) {
			tail := c.seen
			if len(tail) > 200 {
				tail = tail[len(tail)-200:]
			}
			return fmt.Errorf("timeout, last output %q", tail)
		}
		c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, err := c.rd.Read(buf)
		c.seen = append(c.seen, buf[:n]...)
		if c.log != nil {
			c.log.Write(buf[:n])
		}
		if i := bytes.Index(c.seen, []byte(c.fatal)); c.fatal != "" && i >= 0 {
			line, _, _ := bytes.Cut(c.seen[i:], []byte("\n"))
			return fmt.Errorf("%s", bytes.TrimSpace(line))
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if poke != "" {
					c.send(poke)
				}
				continue
			}
			return err
		}
	}
}

// image is an Infix build that can be booted. There are three ways,
// tried in this order.
//
// A current build has a whole disk image, booted through UEFI like
// real hardware. Each VM gets a copy on write overlay of it. This is
// the only way where the VM has slots to install software into, so the
// only one where an upgrade can be tried.
//
// Without UEFI firmware on the host, a current build is booted from
// its kernel with a verified root filesystem that all VMs share read
// only, and configuration on a small LVM disk.
//
// An older release is a kernel and a squashfs that is loaded as a RAM
// disk, with configuration on a separate disk labelled cfg.
type image struct {
	kernel string

	// Whole disk through UEFI. diskFormat is raw or qcow2.
	disk, diskFormat, ovmfCode, ovmfVars string

	// Older layout.
	squashfs string
	ramdisk  int64 // size of squashfs in KiB

	// Newer layout.
	ddi, stub string
	roothash  string
}

// findImage takes either a disk image file, such as infix-x86_64.qcow2
// or infix-x86_64.disk, or the images directory of a build.
func findImage(path string) (*image, error) {
	code, vars := "/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"
	// The disks of the VMs are made in another directory, and
	// qemu-img takes a relative backing file as relative to them.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("no Infix image: %w", err)
	}
	if !st.IsDir() {
		// A disk image has its own bootloader, and that needs UEFI.
		if !exists(code) || !exists(vars) {
			return nil, fmt.Errorf("booting the disk image %s needs the OVMF firmware, %s and %s", path, code, vars)
		}
		format, err := diskFormat(path)
		if err != nil {
			return nil, err
		}
		return &image{disk: path, diskFormat: format, ovmfCode: code, ovmfVars: vars}, nil
	}
	dir := path
	img := &image{kernel: filepath.Join(dir, "bzImage")}
	disk := filepath.Join(dir, "infix-x86_64.disk")
	if exists(disk) && exists(code) && exists(vars) {
		img.disk, img.diskFormat, img.ovmfCode, img.ovmfVars = disk, "raw", code, vars
		return img, nil
	}
	if _, err := os.Stat(img.kernel); err != nil {
		return nil, fmt.Errorf("no Infix image in %s: %w", dir, err)
	}
	ddi, stub := filepath.Join(dir, "infix-x86_64.raw"), filepath.Join(dir, "lvm-stub.disk")
	if _, err := os.Stat(ddi); err == nil {
		if _, err := os.Stat(stub); err != nil {
			return nil, fmt.Errorf("no Infix image in %s: %w", dir, err)
		}
		hash, err := rootHash(ddi)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ddi, err)
		}
		img.ddi, img.stub, img.roothash = ddi, stub, hash
		return img, nil
	}
	img.squashfs = filepath.Join(dir, "rootfs.squashfs")
	st, err = os.Stat(img.squashfs)
	if err != nil {
		return nil, fmt.Errorf("no Infix image in %s, it has neither infix-x86_64.raw nor rootfs.squashfs", dir)
	}
	img.ramdisk = (st.Size() + 1023) / 1024
	return img, nil
}

// boot makes the writable disk of one VM and returns the QEMU
// arguments that boot it. They follow what Infix's own run.sh does for
// each layout.
func (img *image) boot(dir, name, memory string) ([]string, error) {
	if img.disk != "" {
		// The firmware keeps its settings in a file of its own.
		vars := filepath.Join(dir, name+".vars.fd")
		raw, err := os.ReadFile(img.ovmfVars)
		if err == nil {
			err = os.WriteFile(vars, raw, 0o600)
		}
		if err != nil {
			return nil, err
		}
		disk := filepath.Join(dir, name+".qcow2")
		out, err := exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "-F", img.diskFormat,
			"-o", "backing_file="+img.disk, disk, "8G").CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("qemu-img: %v: %s", err, out)
		}
		return []string{
			"-M", "q35,smm=on,accel=kvm:tcg", "-cpu", "max", "-m", memory,
			"-drive", "if=pflash,unit=0,format=raw,readonly=on,file=" + img.ovmfCode,
			"-drive", "if=pflash,unit=1,format=raw,file=" + vars,
			"-drive", "id=disk-sys,if=none,format=qcow2,file=" + disk,
			"-device", "virtio-blk-pci,drive=disk-sys",
		}, nil
	}
	if img.ddi != "" {
		disk := filepath.Join(dir, name+".qcow2")
		out, err := exec.Command("qemu-img", "create", "-q", "-f", "qcow2", "-F", "raw",
			"-o", "backing_file="+img.stub, disk, "8G").CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("qemu-img: %v: %s", err, out)
		}
		return []string{
			"-M", "q35,smm=on,accel=kvm:tcg", "-cpu", "max", "-m", memory,
			"-kernel", img.kernel,
			"-append", "root=/dev/mapper/root roothash=" + img.roothash + " console=ttyS0,115200 loglevel=4",
			"-drive", "id=disk-stub,if=none,format=qcow2,file=" + disk,
			"-device", "virtio-blk-pci,drive=disk-stub",
			"-drive", "id=disk-ddi,if=none,format=raw,read-only=on,file=" + img.ddi,
			"-device", "virtio-blk-pci,drive=disk-ddi",
		}, nil
	}

	mkfs, err := findTool("mkfs.ext4")
	if err != nil {
		return nil, err
	}
	disk := filepath.Join(dir, name+".cfg")
	if err := os.WriteFile(disk, nil, 0o600); err == nil {
		err = os.Truncate(disk, 16<<20)
	}
	if err != nil {
		return nil, err
	}
	if out, err := exec.Command(mkfs, "-q", "-F", "-L", "cfg", disk).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("mkfs.ext4: %v: %s", err, out)
	}
	return []string{
		"-M", "pc,accel=kvm:tcg", "-cpu", "max", "-m", memory,
		"-kernel", img.kernel, "-initrd", img.squashfs,
		"-append", fmt.Sprintf("console=ttyS0,115200 root=/dev/ram0 ramdisk_size=%d quiet", img.ramdisk),
		"-drive", "file=" + disk + ",if=virtio,format=raw",
	}, nil
}

// diskFormat tells a qcow2 image from a raw one by how the file starts.
func diskFormat(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return "", fmt.Errorf("%s is not a disk image: %w", path, err)
	}
	if string(magic) == "QFI\xfb" {
		return "qcow2", nil
	}
	return "raw", nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// rootHash gives the dm-verity root hash of a disk image. Infix stores
// it as the unique GUIDs of the first two GPT partitions, the root
// filesystem and its hash tree.
func rootHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	const sector = 512
	hdr := make([]byte, 92)
	if _, err := f.ReadAt(hdr, sector); err != nil {
		return "", err
	}
	if string(hdr[:8]) != "EFI PART" {
		return "", fmt.Errorf("no GPT partition table")
	}
	first := int64(binary.LittleEndian.Uint64(hdr[72:])) * sector
	size := int64(binary.LittleEndian.Uint32(hdr[84:]))
	if size < 32 || binary.LittleEndian.Uint32(hdr[80:]) < 2 {
		return "", fmt.Errorf("GPT has fewer than two partitions")
	}
	hash := ""
	for i := int64(0); i < 2; i++ {
		g := make([]byte, 16)
		if _, err := f.ReadAt(g, first+i*size+16); err != nil {
			return "", err
		}
		// A GUID is written with its first three fields byte swapped.
		hash += fmt.Sprintf("%02x%02x%02x%02x%02x%02x%02x%02x%x",
			g[3], g[2], g[1], g[0], g[5], g[4], g[7], g[6], g[8:])
	}
	return hash, nil
}

// bridgeNet returns the first three octets of the bridge's IPv4 network
// with a trailing dot, and its prefix length. Only a /24 is handled.
func bridgeNet(name string) (string, int, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return "", 0, fmt.Errorf("bridge %s: %w", name, err)
	}
	addrs, _ := ifc.Addrs()
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil {
			continue
		}
		if ones, _ := ipn.Mask.Size(); ones != 24 {
			continue
		}
		ip := ipn.IP.To4()
		return fmt.Sprintf("%d.%d.%d.", ip[0], ip[1], ip[2]), 24, nil
	}
	return "", 0, fmt.Errorf("bridge %s has no IPv4 /24 address to put the VMs next to", name)
}

// findTool looks for a program in PATH and in the sbin directories,
// which are often not in a user's PATH.
func findTool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found, it is needed to make the VM disks", strings.TrimSpace(name))
}
