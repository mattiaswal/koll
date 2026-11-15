package server

import (
	"context"
	"time"
)

// PollAlarmsOnce is one round of the alarm poll.
func (s *Server) PollAlarmsOnce(ctx context.Context) { s.pollAlarmsOnce(ctx) }

// FastUpgrades shortens the waits of an upgrade for the fake devices,
// which install and restart in a fraction of a second. It returns a
// function that puts the real ones back.
func FastUpgrades() func() {
	poll, start, install, boot := upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime
	upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime =
		10*time.Millisecond, 2*time.Second, 5*time.Second, 5*time.Second
	return func() {
		upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime = poll, start, install, boot
	}
}
