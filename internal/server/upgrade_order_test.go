package server_test

import (
	"testing"
	"time"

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

// A device on a poor link is off the network when the upgrade gets to
// it, and comes back a little later. It is waited for, not failed.
func TestUpgradeDeviceAwayAtFirst(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, ids := demo(t)
	dev(n, "access2").Away(400 * time.Millisecond)

	// As the canary, where giving up would stop the whole upgrade.
	u := runUpgrade(t, s, ids["access2"])
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	for name, v := range versions(n) {
		if v != "2.0" {
			t.Errorf("%s runs %s, want 2.0", name, v)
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

// A device works its boot time out from its clock each time it is
// asked, so it can differ by a second without a restart. That is not
// taken for the device having come back.
func TestUpgradeBootTimeWobbles(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	dev(n, "access2").WobblyBootTime = true
	dev(n, "access2").DropRestarts = 2 // so it keeps answering after being asked

	u := runUpgrade(t, s, "")
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if _, v := dev(n, "access2").Booted(); v != "2.0" {
		t.Fatalf("access2 runs %s, want 2.0", v)
	}
}

// An installation that takes long does not use up the wait for the
// boot order, which shows what was written a moment after the installer
// is done.
func TestUpgradeSlowInstall(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	dev(n, "access2").SlowInstall = 2300 * time.Millisecond // past the two seconds a start may take here
	dev(n, "access2").LateBootOrder = 200 * time.Millisecond

	u := runUpgrade(t, s, "")
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
}

// A device that was installed on before and never restarted has its
// spare slot first in the boot order already. Installing again changes
// nothing there, and is still a success.
func TestUpgradeSpareSlotAlreadyFirst(t *testing.T) {
	defer server.FastUpgrades()()
	s, n, _ := demo(t)
	dev(n, "access2").SpareFirst()
	s.ProbeAll(t.Context())

	u := runUpgrade(t, s, "")
	if u.State != "done" {
		t.Fatalf("upgrade: %+v", u)
	}
	if _, v := dev(n, "access2").Booted(); v != "2.0" {
		t.Fatalf("access2 runs %s, want 2.0", v)
	}
}
