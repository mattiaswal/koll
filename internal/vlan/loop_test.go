package vlan

import (
	"testing"

	"github.com/mattiaswal/koll/internal/topology"
)

func TestLooped(t *testing.T) {
	wire := func(a, ap, b, bp string) topology.Link {
		return topology.Link{A: topology.End{Node: a, Port: ap}, B: topology.End{Node: b, Port: bp}}
	}
	mesh := func(a, b string) topology.Link {
		l := wire(a, "mesh0", b, "mesh0")
		l.Wifi = &topology.Wifi{Kind: "mesh"}
		return l
	}
	for _, c := range []struct {
		what  string
		links []topology.Link
		want  bool
	}{
		{"nothing", nil, false},
		{"a chain", []topology.Link{wire("a", "e1", "b", "e1"), wire("b", "e2", "c", "e1")}, false},
		{"a ring of cables", []topology.Link{wire("a", "e1", "b", "e1"), wire("b", "e2", "c", "e1"), wire("c", "e2", "a", "e2")}, true},
		{"two cables between the same two", []topology.Link{wire("a", "e1", "b", "e1"), wire("a", "e2", "b", "e2")}, true},
		// Each switch has the one mesh port, so the bridges see no loop.
		{"three that all hear each other", []topology.Link{mesh("a", "b"), mesh("b", "c"), mesh("c", "a")}, false},
		{"a mesh and a cable to one more", []topology.Link{mesh("a", "b"), mesh("b", "c"), mesh("c", "a"), wire("c", "e1", "d", "e1")}, false},
		{"a mesh and a cable inside it", []topology.Link{mesh("a", "b"), mesh("b", "c"), mesh("c", "a"), wire("a", "e1", "b", "e1")}, true},
	} {
		if got := Looped(c.links); got != c.want {
			t.Errorf("%s: looped %v, want %v", c.what, got, c.want)
		}
	}
}
