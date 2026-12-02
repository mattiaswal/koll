package server_test

import (
	"reflect"
	"testing"
)

type portLists struct {
	Devices []struct {
		ID, Label string
		Ports     []string
	}
}

// Ports without link are listed, and switched off only when asked. A
// port that got link between the list and the request is left alone.
func TestDisableUnusedPorts(t *testing.T) {
	s, n, ids := demo(t)

	var list portLists
	post(t, s, "/api/ports/unused", map[string]any{}, &list, 200)
	if len(list.Devices) != 6 {
		t.Fatalf("%d devices have unused ports, want 6: %+v", len(list.Devices), list)
	}
	ports := map[string][]string{}
	for _, d := range list.Devices {
		ports[d.ID] = d.Ports
	}
	if want := []string{"e3", "e4", "e5", "e6", "e7", "e8"}; !reflect.DeepEqual(ports[ids["core1"]], want) {
		t.Fatalf("core1: %v, want %v", ports[ids["core1"]], want)
	}
	if dev(n, "core1").Config("e3")["enabled"] != nil {
		t.Fatal("listing changed config")
	}

	// Somebody plugs a cable in while the user reads the list.
	n.Link(dev(n, "core1"), "e8", dev(n, "core2"), "e8")

	var res struct {
		Results []struct {
			Label             string
			Disabled, Skipped []string
			Error             string
			Saved             bool
		}
	}
	post(t, s, "/api/ports/disable", map[string]any{"ports": ports, "save": true}, &res, 200)
	if len(res.Results) != 6 {
		t.Fatalf("results: %+v", res.Results)
	}
	for _, r := range res.Results {
		if r.Error != "" || !r.Saved {
			t.Errorf("%s: %+v", r.Label, r)
		}
		if r.Label == "core1" {
			if !reflect.DeepEqual(r.Disabled, []string{"e3", "e4", "e5", "e6", "e7"}) || !reflect.DeepEqual(r.Skipped, []string{"e8"}) {
				t.Errorf("core1: %+v", r)
			}
		}
	}
	core1 := dev(n, "core1")
	if core1.Config("e3")["enabled"] != false || core1.Config("e8")["enabled"] != nil || core1.Config("e1")["enabled"] != nil {
		t.Errorf("core1 config: e3 %v, e8 %v, e1 %v", core1.Config("e3"), core1.Config("e8"), core1.Config("e1"))
	}
	if !core1.Saved() {
		t.Error("core1 was not saved to startup")
	}

	// With everything switched off there is nothing left to list.
	post(t, s, "/api/ports/unused", map[string]any{}, &list, 200)
	if len(list.Devices) != 0 {
		t.Fatalf("still unused after disabling: %+v", list.Devices)
	}
}

// A port that is to stay on with nothing in it has its alarm shelved.
// The alarm goes away, and the port is not among those to switch off.
func TestShelvePorts(t *testing.T) {
	s, n, ids := demo(t)
	core1 := ids["core1"]
	unused := func() []string {
		var list portLists
		post(t, s, "/api/ports/unused", map[string]any{}, &list, 200)
		for _, d := range list.Devices {
			if d.ID == core1 {
				return d.Ports
			}
		}
		return nil
	}
	type topo struct {
		Nodes []struct {
			ID   string
			Info struct {
				Config     string
				Alarms     []struct{ Resource string }
				Interfaces []struct {
					Name    string
					Shelved bool
				}
			}
		}
	}
	shelved := func(tp topo) (ports []string, alarms int, config string) {
		for _, node := range tp.Nodes {
			if node.ID != core1 {
				continue
			}
			for _, i := range node.Info.Interfaces {
				if i.Shelved {
					ports = append(ports, i.Name)
				}
			}
			return ports, len(node.Info.Alarms), node.Info.Config
		}
		return nil, 0, ""
	}

	var tp topo
	post(t, s, "/api/ports/shelve", map[string]any{"node": core1, "ports": []string{"e3", "e4"}, "shelve": true}, &tp, 200)
	if ports, alarms, config := shelved(tp); !reflect.DeepEqual(ports, []string{"e3", "e4"}) || alarms != 4 || config != "unsaved" {
		t.Fatalf("after shelving e3 and e4: shelved %v, %d alarms, config %s", ports, alarms, config)
	}
	if want := []string{"e5", "e6", "e7", "e8"}; !reflect.DeepEqual(unused(), want) {
		t.Fatalf("unused: %v, want %v", unused(), want)
	}

	// Disabling the unused ports leaves the shelved ones on, also
	// when they are asked for.
	post(t, s, "/api/ports/disable", map[string]any{"ports": map[string][]string{core1: {"e3", "e5", "e6", "e7", "e8"}}}, nil, 200)
	if dev(n, "core1").Config("e3")["enabled"] != nil || dev(n, "core1").Config("e5")["enabled"] != false {
		t.Fatalf("e3 %v, e5 %v", dev(n, "core1").Config("e3"), dev(n, "core1").Config("e5"))
	}

	// Taking the last port out takes the shelf away. An empty one
	// would shelve every alarm.
	post(t, s, "/api/ports/shelve", map[string]any{"node": core1, "ports": []string{"e3"}, "shelve": false}, &tp, 200)
	tp = topo{} // what is not in the answer must not be left from the last one
	post(t, s, "/api/ports/shelve", map[string]any{"node": core1, "ports": []string{"e4"}, "shelve": false}, &tp, 200)
	if ports, alarms, _ := shelved(tp); len(ports) != 0 || alarms != 2 {
		t.Fatalf("after taking them back: shelved %v, %d alarms, want none and 2 for e3 and e4", ports, alarms)
	}

	post(t, s, "/api/ports/shelve", map[string]any{"node": core1, "ports": []string{"lo"}, "shelve": true}, nil, 400)
}
