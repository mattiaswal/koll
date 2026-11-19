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
	poll, start, install, boot, resend := upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime, upgradeResend
	reach, pause := upgradeReach, upgradeRetryPause
	settle, jitter := upgradeSettle, upgradeBootJitter
	// The fake devices restart in well under a second, so a boot time
	// has to match to the second to count as the same run.
	upgradeSettle, upgradeBootJitter = time.Second, 1500*time.Millisecond
	upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime, upgradeResend =
		10*time.Millisecond, 2*time.Second, 5*time.Second, 5*time.Second, 100*time.Millisecond
	upgradeReach, upgradeRetryPause = 3*time.Second, 20*time.Millisecond
	return func() {
		upgradePoll, upgradeStartLimit, upgradeInstallTime, upgradeBootTime, upgradeResend = poll, start, install, boot, resend
		upgradeReach, upgradeRetryPause = reach, pause
		upgradeSettle, upgradeBootJitter = settle, jitter
	}
}
