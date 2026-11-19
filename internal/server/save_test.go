package server_test

import (
	"testing"
)

type configStates struct {
	Nodes []struct {
		ID, Label string
		Info      struct{ Config string }
	}
}

func states(c configStates) map[string]string {
	out := map[string]string{}
	for _, n := range c.Nodes {
		out[n.Label] = n.Info.Config
	}
	return out
}

// A change that is not saved shows on the device until it is saved.
func TestUnsavedConfig(t *testing.T) {
	s, n, ids := demo(t)

	var topo configStates
	post(t, s, "/api/refresh", nil, &topo, 200)
	for name, st := range states(topo) {
		if st != "saved" {
			t.Fatalf("%s is %q before anything was changed", name, st)
		}
	}

	// A VLAN on core1 only, applied without saving.
	post(t, s, "/api/vlan/apply", request(ids, "core1", "e5", "core1", "e6", 30), nil, 200)
	topo = configStates{}
	post(t, s, "/api/refresh", nil, &topo, 200)
	if st := states(topo); st["core1"] != "unsaved" || st["core2"] != "saved" {
		t.Fatalf("after an unsaved change: %v", st)
	}

	var res struct {
		Results  []struct{ Label, Error string }
		Topology configStates
	}
	post(t, s, "/api/save", map[string]any{"nodes": []string{ids["core1"]}}, &res, 200)
	if len(res.Results) != 1 || res.Results[0].Label != "core1" || res.Results[0].Error != "" {
		t.Fatalf("save: %+v", res.Results)
	}
	if st := states(res.Topology); st["core1"] != "saved" {
		t.Fatalf("after saving: %v", st)
	}
	if !dev(n, "core1").Saved() {
		t.Fatal("core1 startup was not written")
	}

	post(t, s, "/api/save", map[string]any{"nodes": []string{"nope"}}, nil, 400)
}

// A save that names a device that is gone is refused before any device
// is saved, not with saves on the others under way.
func TestSaveWithUnknownDevice(t *testing.T) {
	s, n, ids := demo(t)
	post(t, s, "/api/vlan/apply", request(ids, "core1", "e5", "core1", "e6", 30), nil, 200)
	post(t, s, "/api/save", map[string]any{"nodes": []string{ids["core1"], "nope"}}, nil, 400)
	if dev(n, "core1").Saved() {
		t.Fatal("core1 was saved by a request that was refused")
	}
}
