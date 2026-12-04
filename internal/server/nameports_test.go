package server

import (
	"net"
	"testing"

	"github.com/mattiaswal/koll/internal/topology"
)

// A computer gives the MAC address of its port over LLDP. For this
// machine the name of the port is known, and only for it.
func TestNamePorts(t *testing.T) {
	old := Interfaces
	defer func() { Interfaces = old }()
	Interfaces = func() ([]net.Interface, error) {
		mac, _ := net.ParseMAC("48:45:e6:da:62:4d")
		return []net.Interface{{Name: "lo"}, {Name: "wlan0", HardwareAddr: mac}}, nil
	}
	g := &topology.Graph{
		Nodes: []topology.Node{{ID: "d1", Managed: true}, {ID: "n:me"}, {ID: "n:other"}},
		Links: []topology.Link{
			{A: topology.End{Node: "d1", Port: "wifi1"}, B: topology.End{Node: "n:me", Port: "48-45-E6-DA-62-4D"}},
			{A: topology.End{Node: "n:other", Port: "48:45:e6:da:62:4d"}, B: topology.End{Node: "d1", Port: "e1"}},
		},
	}
	s := &Server{Origin: "n:me"}
	s.namePorts(g)
	if got := g.Links[0].B.Port; got != "wlan0" {
		t.Errorf("the port of this machine: %q, want wlan0", got)
	}
	if got := g.Links[1].A.Port; got != "48:45:e6:da:62:4d" {
		t.Errorf("the port of another machine: %q, want it left alone", got)
	}
}
