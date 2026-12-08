//go:build !darwin

package daemon

// platformSleepHold is nil off macOS: keep_awake has no effect there.
var platformSleepHold sleepHold
