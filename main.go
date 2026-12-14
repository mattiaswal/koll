// Koll is a web application for configuring a network of RESTCONF
// devices as one unit.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/qemu"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/internal/tui"
	"github.com/mattiaswal/koll/internal/window"
	"github.com/mattiaswal/koll/web"
)

// accessKey gives the key the UI has to carry, see Server.RequireKey.
// It is made once and kept in a file only the user can read, so that
// an address that was opened or saved in a browser goes on working the
// next time Koll is started. Where it cannot be kept it is made anew.
func accessKey() string {
	fresh := func() string {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			log.Fatal(err)
		}
		return hex.EncodeToString(b)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return fresh()
	}
	dir = filepath.Join(dir, "koll")
	file := filepath.Join(dir, "key")
	if raw, err := os.ReadFile(file); err == nil {
		if key := strings.TrimSpace(string(raw)); len(key) >= 32 {
			return key
		}
	}
	key := fresh()
	if os.MkdirAll(dir, 0o700) == nil {
		// It is not a project, and is not listed as one: see Peek.
		os.WriteFile(file, []byte(key+"\n"), 0o600)
	}
	return key
}

// version is what this build of Koll is. make sets it from the latest
// tag. A plain go build leaves it as it is here.
var version = "dev"

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to serve the UI on")
	hosts := flag.String("host", "", "host `names` the UI may be opened under, with commas between. By IP address and as localhost it always may")
	file := flag.String("project", "network.json", "project file")
	fake := flag.Bool("sim", false, "run against built-in fake devices, without a project file")
	image := flag.String("qemu", "", "run against Infix virtual machines booted from this `image`, a disk image file or the images directory of a build, without a project file")
	watch := flag.Bool("watch", true, "hold a notification stream open to each device and show changes as they happen")
	bridge := flag.String("qemu-bridge", "virbr0", "host bridge for the management ports of the virtual machines")
	noui := flag.Bool("noui", false, "show no window: serve the UI only, to open in a browser")
	text := flag.Bool("tui", false, "show the UI in this terminal, for where there is no desktop")
	browser := flag.String("browser", "", "the browser to show the window with, of the Chromium kind. The default is the first one found")
	say := flag.Bool("version", false, "say which version of Koll this is, and stop")
	flag.Parse()
	if *say {
		fmt.Println("koll", version)
		return
	}
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })

	if *fake || *image != "" {
		*file = ""
	}
	if *noui && *text {
		log.Fatal("-tui is a UI and -noui is none, pick one")
	}
	// Koll is a program on the desktop unless it is told otherwise:
	// the UI is in a window of its own, and it stops when the window
	// is closed.
	app := !*noui && !*text
	// The page is still served, for whoever wants it, on a port
	// nobody has to pick.
	if *text && !given["listen"] {
		*listen = "127.0.0.1:0"
	}
	// The window, when there is to be one.
	var show func(url string) *exec.Cmd
	said := func(url string) {}
	if app {
		bin, err := window.Find(*browser)
		if err != nil {
			log.Fatal(err)
		}
		cache, err := os.UserCacheDir()
		if err != nil {
			log.Fatal(err)
		}
		cache = filepath.Join(cache, "koll")
		if err := os.MkdirAll(cache, 0o700); err != nil {
			log.Fatal(err)
		}
		show = func(url string) *exec.Cmd {
			cmd, err := window.Open(bin, url, filepath.Join(cache, "window"))
			if err != nil {
				log.Fatal(err)
			}
			return cmd
		}
		say, running, err := window.Single(filepath.Join(cache, "running"))
		if err != nil {
			log.Fatalf("another koll seems to be running with a window, but does not say where: %v", err)
		}
		if running != "" {
			// Started twice, as from the menu of the desktop. Two
			// would write the same project file.
			show(running).Wait()
			return
		}
		said = say
		// Nobody picks the port of a program on the desktop.
		if !given["listen"] {
			*listen = "127.0.0.1:0"
		}
	}
	// Nobody is in the directory a program is started from on the
	// desktop, so the projects are kept in one place, and the user is
	// asked which of them to open.
	choose := ""
	if (app || *text) && !given["project"] && *file != "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			log.Fatal(err)
		}
		dir = filepath.Join(dir, "koll")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Fatal(err)
		}
		*file, choose = "", dir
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
	var win atomic.Pointer[exec.Cmd]
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		// Stops a boot in progress. That makes main exit on its own
		// if it had not come as far as ready.
		interrupt()
		<-ready
		cleanup()
		// A window that is still open has nothing left to show.
		if w := win.Load(); w != nil && w.Process != nil {
			w.Process.Kill()
		}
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
	s.Version = version
	if choose != "" {
		s.Choose(choose)
	}
	key := accessKey()
	s.RequireKey(key)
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

	if *watch {
		go s.Watch(context.Background())
	}

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		cleanup()
		log.Fatal(err)
	}
	// The key is after the #, which a browser keeps to itself: it is
	// not sent to the server, and so is in no log of requests.
	url := "http://" + l.Addr().String() + "/#key=" + key
	log.Printf("serving on %s", url)
	if show != nil {
		said(url)
		w := show(url)
		win.Store(w)
		go func() {
			if err := w.Wait(); err != nil {
				log.Printf("the window: %v", err)
			}
			// Leave the same way as on Ctrl-C.
			sig <- syscall.SIGTERM
		}()
	}
	if *text {
		go http.Serve(l, s)
		// What is logged from here on would be written across the
		// screen.
		lines := tui.NewLog()
		log.SetOutput(lines)
		err := tui.Run(context.Background(), url, lines)
		log.SetOutput(os.Stderr)
		if err != nil {
			cleanup()
			log.Fatal(err)
		}
		// Leave the same way as on Ctrl-C.
		sig <- syscall.SIGTERM
		select {}
	}
	err = http.Serve(l, s)
	cleanup()
	log.Fatal(err)
}
