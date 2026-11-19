// Koll is a web application for configuring a network of RESTCONF
// devices as one unit.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/qemu"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/web"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to serve the UI on")
	hosts := flag.String("host", "", "host `names` the UI may be opened under, with commas between. By IP address and as localhost it always may")
	file := flag.String("project", "network.json", "project file")
	fake := flag.Bool("sim", false, "run against built-in fake devices, without a project file")
	image := flag.String("qemu", "", "run against Infix virtual machines booted from this `image`, a disk image file or the images directory of a build, without a project file")
	watch := flag.Bool("watch", true, "hold a notification stream open to each device and show changes as they happen")
	alarmPoll := flag.Duration("alarm-poll", 10*time.Second, "how often to look for changed alarms while a page is open, 0 for never")
	bridge := flag.String("qemu-bridge", "virbr0", "host bridge for the management ports of the virtual machines")
	flag.Parse()

	if *fake || *image != "" {
		*file = ""
	}
	proj, err := project.Open(*file)
	if err != nil {
		log.Fatal(err)
	}

	// cleanup stops whatever network was started. It runs on every way
	// out, since virtual machines left behind hold memory and ports.
	cleanup := func() {}
	ctx, interrupt := context.WithCancel(context.Background())
	ready := make(chan struct{}) // closed when cleanup has its final value
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		// Stops a boot in progress. That makes main exit on its own
		// if it had not come as far as ready.
		interrupt()
		<-ready
		cleanup()
		os.Exit(0)
	}()

	var seed *project.Device
	var rest []project.Device // devices to add if the seed does not lead to them
	var sshAddr func(string) string
	switch {
	case *image != "":
		log.Printf("qemu: booting Infix from %s, this takes a minute", *image)
		lab, err := qemu.Start(ctx, qemu.Config{Image: *image, Bridge: *bridge})
		if err != nil {
			log.Fatal(err)
		}
		cleanup = lab.Close
		for i, vm := range lab.VMs {
			d := project.Device{Address: vm.Address, Username: qemu.User, Password: qemu.Pass}
			if i > 0 {
				rest = append(rest, d)
				continue
			}
			if d, err = proj.Add(d); err != nil {
				cleanup()
				log.Fatal(err)
			}
			seed = &d
		}
	case *fake:
		n := sim.Lab()
		n.Start()
		cleanup = n.Close
		d, err := proj.Add(project.Device{Address: n.Devices[0].Address(), Username: sim.User, Password: sim.Pass})
		if err != nil {
			log.Fatal(err)
		}
		seed = &d
		sshAddr = n.SSHAddr
	}
	close(ready)

	s := server.New(proj, web.FS())
	s.GuardHost(strings.FieldsFunc(*hosts, func(r rune) bool { return r == ',' || r == ' ' })...)
	if sshAddr != nil {
		s.SSHAddr = sshAddr
	}
	go func() {
		ctx := context.Background()
		s.ProbeAll(ctx)
		if seed == nil {
			return
		}
		s.Spread(ctx, *seed)
		if len(rest) == 0 {
			return
		}
		// The first device leads to the others when they advertise a
		// management address over LLDP. Right after boot they have not
		// yet, so keep following for as long as an LLDP round takes.
		found := func() int {
			have := map[string]bool{}
			for _, d := range proj.Devices() {
				have[d.Address] = true
			}
			n := 0
			for _, d := range rest {
				if have[d.Address] {
					n++
				}
			}
			return n
		}
		for deadline := time.Now().Add(45 * time.Second); found() < len(rest) && time.Now().Before(deadline); {
			time.Sleep(5 * time.Second)
			s.ProbeAll(ctx)
			for _, d := range proj.Devices() {
				s.Spread(ctx, d)
			}
		}
		if n := found(); n == len(rest) {
			log.Printf("all %d other devices were found by following LLDP from the first one", n)
			return
		}
		// Infix before 26.11 reports its neighbors without an address,
		// and then there is nothing to follow. The addresses are known
		// here, so use them.
		missing := 0
		for _, d := range rest {
			if _, err := proj.Add(d); err == nil {
				missing++
			}
		}
		log.Printf("%d devices could not be reached by following LLDP and were added by their known addresses. Older Infix reports its neighbors without a management address.", missing)
		s.ProbeAll(ctx)
	}()

	if *alarmPoll > 0 {
		go s.PollAlarms(context.Background(), *alarmPoll)
	}
	if *watch {
		go s.Watch(context.Background())
	}

	log.Printf("serving on http://%s", *listen)
	err = http.ListenAndServe(*listen, s)
	cleanup()
	log.Fatal(err)
}
