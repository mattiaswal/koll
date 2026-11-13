// Koll is a web application for configuring a network of RESTCONF
// devices as one unit.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"

	"github.com/mattiaswal/koll/internal/project"
	"github.com/mattiaswal/koll/internal/server"
	"github.com/mattiaswal/koll/internal/sim"
	"github.com/mattiaswal/koll/web"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to serve the UI on")
	file := flag.String("project", "network.json", "project file")
	demo := flag.Bool("sim", false, "run against a simulated network, without a project file")
	flag.Parse()

	if *demo {
		*file = ""
	}
	proj, err := project.Open(*file)
	if err != nil {
		log.Fatal(err)
	}
	var seed *project.Device
	var sshAddr func(string) string
	if *demo {
		n := sim.Lab()
		n.Start()
		defer n.Close()
		d, err := proj.Add(project.Device{Address: n.Devices[0].Address(), Username: sim.User, Password: sim.Pass})
		if err != nil {
			log.Fatal(err)
		}
		seed = &d
		sshAddr = n.SSHAddr
	}

	s := server.New(proj, web.FS())
	if sshAddr != nil {
		s.SSHAddr = sshAddr
	}
	go func() {
		s.ProbeAll(context.Background())
		if seed != nil {
			s.Spread(context.Background(), *seed)
		}
	}()

	log.Printf("serving on http://%s", *listen)
	log.Fatal(http.ListenAndServe(*listen, s))
}
