package server_test

import (
	"testing"

	"github.com/mattiaswal/koll/internal/server"
)

// The devices are restarted furthest first. Here the tool is taken to
// sit at core1, so the demo network is this far away:
//
//	core1 0, core2 and dist1 1, dist2 and access1 2, access2 3
//
// A device must be told to restart before the ones it is reached
// through go down.
func TestUpgradeRestartOrder(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	s.Origin = ids["core1"]

	u := runUpgrade(t, s, "")
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	tiers := [][]string{{"access2"}, {"dist2", "access1"}, {"core2", "dist1"}, {"core1"}}
	for i := 0; i+1 < len(tiers); i++ {
		for _, far := range tiers[i] {
			for _, near := range tiers[i+1] {
				if !dev(n, far).BootTime().Before(dev(n, near).BootTime()) {
					t.Errorf("%s restarted at %v, not before %s at %v",
						far, dev(n, far).BootTime(), near, dev(n, near).BootTime())
				}
			}
		}
	}
}

// A restart request that never reaches the device is sent again, so the
// device does not sit on its old software until the upgrade gives up.
func TestUpgradeRestartLost(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	dev(n, "access2").DropRestarts = 2

	u := runUpgrade(t, s, "")
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if _, v := dev(n, "access2").Booted(); v != "2.0" {
		t.Fatalf("access2 runs %s, want 2.0", v)
	}
}
