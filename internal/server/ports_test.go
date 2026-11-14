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
