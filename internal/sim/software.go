package sim

import (
	"bufio"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// software is the software side of a fake device: two slots, a boot
// order, and an installer that fetches a bundle for real and writes it
// to the slot that is not running.
type software struct {
	versions  map[string]string // by slot
	bootOrder []string
	booted    string
	bootTime  time.Time
	operation string
	percent   int
	message   string
	lastError string
	downUntil time.Time
	reads     int // how many times the state has been asked for
}

func newSoftware() *software {
	return &software{
		versions:  map[string]string{"primary": "1.0", "secondary": "0.9"},
		bootOrder: []string{"primary", "secondary", "net"},
		booted:    "primary",
		bootTime:  time.Now(),
		operation: "idle",
	}
}

// compatible is the device type: devices with the same number of ports
// take the same software.
func (d *Device) compatible() string {
	return fmt.Sprintf("sim-%dp", d.physPorts())
}

func (d *Device) physPorts() int {
	n := 0
	for _, p := range d.Ports {
		if d.wifi[p] == nil {
			n++
		}
	}
	return n
}

// Booted returns the slot the device runs from and the version in it.
func (d *Device) Booted() (slot, version string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sw.booted, d.sw.versions[d.sw.booted]
}

// Away takes the device off the network for a while, without it
// restarting, as on a link that comes and goes.
func (d *Device) Away(dur time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sw.downUntil = time.Now().Add(dur)
	d.dropStreams()
}

// BootTime is when the device last started.
func (d *Device) BootTime() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sw.bootTime
}

func (d *Device) softwareState() obj {
	sw := d.sw
	boot := sw.bootTime
	if sw.reads++; d.WobblyBootTime && sw.reads%2 == 1 {
		boot = boot.Add(time.Second)
	}
	installer := obj{"operation": sw.operation, "progress": obj{"percentage": sw.percent, "message": sw.message}}
	if sw.lastError != "" {
		installer["last-error"] = sw.lastError
	}
	var slots []obj
	for _, name := range []string{"primary", "secondary"} {
		state := "inactive"
		if name == sw.booted {
			state = "booted"
		}
		slots = append(slots, obj{
			"name": "rootfs." + name, "bootname": name, "class": "rootfs", "state": state,
			"bundle": obj{"compatible": d.compatible(), "version": sw.versions[name]},
		})
	}
	return obj{
		"clock": obj{"boot-datetime": boot.Format(time.RFC3339Nano)},
		"infix-system:software": obj{
			"compatible": d.compatible(),
			"booted":     sw.booted,
			"boot-order": sw.bootOrder,
			"installer":  installer,
			"slot":       slots,
		},
	}
}

// install does what install-bundle does on a device. It runs in the
// background, like the real one, and reports through the installer
// state. The version of a bundle is its first line.
func (d *Device) install(url string) {
	set := func(fn func(sw *software)) {
		d.mu.Lock()
		fn(d.sw)
		d.mu.Unlock()
	}
	set(func(sw *software) {
		sw.operation, sw.percent, sw.message, sw.lastError = "installing", 0, "Downloading", ""
	})
	stop := func(msg string) {
		set(func(sw *software) { sw.operation, sw.message, sw.lastError = "idle", "Installation failed", msg })
	}
	time.Sleep(30 * time.Millisecond)

	resp, err := http.Get(url)
	if err != nil {
		stop("Failed to download bundle: " + err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		stop("Failed to download bundle: " + resp.Status)
		return
	}
	version, _ := bufio.NewReader(resp.Body).ReadString('\n')
	version = strings.TrimSpace(version)
	set(func(sw *software) { sw.percent, sw.message = 60, "Copying image to rootfs" })
	time.Sleep(30 * time.Millisecond)

	time.Sleep(d.SlowInstall)

	if d.FailInstall != "" {
		stop(d.FailInstall)
		return
	}
	var order []string
	set(func(sw *software) {
		spare := "secondary"
		if sw.booted == "secondary" {
			spare = "primary"
		}
		sw.versions[spare] = version
		order = []string{spare, sw.booted, "net"}
		sw.operation, sw.percent, sw.message = "idle", 100, "Installing done."
	})
	time.Sleep(d.LateBootOrder)
	set(func(sw *software) { sw.bootOrder = order })
}

// SpareFirst puts the slot the device does not run from first in the
// boot order, as it is after an installation that the device never
// restarted into.
func (d *Device) SpareFirst() {
	d.mu.Lock()
	defer d.mu.Unlock()
	sw := d.sw
	spare := "secondary"
	if sw.booted == "secondary" {
		spare = "primary"
	}
	sw.bootOrder = []string{spare, sw.booted, "net"}
}

// restart takes the device away for a moment and brings it back from
// the first slot in the boot order, or from the old one with FailBoot,
// as when new software does not start and the bootloader falls back.
func (d *Device) restart() {
	sw := d.sw
	d.dropStreams()
	sw.downUntil = time.Now().Add(120 * time.Millisecond)
	// A real device takes half a minute or more to start. The fake one
	// is back in a moment, to keep the tests short, but its boot time
	// says what a real one would.
	sw.bootTime = sw.downUntil.Add(30 * time.Second)
	if !d.FailBoot {
		sw.booted = sw.bootOrder[0]
	}
}
