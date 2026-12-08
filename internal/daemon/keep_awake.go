package daemon

import (
	"log/slog"
	"time"
)

// sleepHold acquires an OS assertion that keeps the machine from idle-sleeping
// until release is called. done closes if the assertion ends on its own (its
// holder process died), so the next sync can take a new one. A nil sleepHold
// means the platform has none, and keep_awake does nothing there.
type sleepHold func() (release func(), done <-chan struct{}, err error)

// newSleepHold is the platform's sleepHold. Tests replace it.
var newSleepHold = platformSleepHold

// keepAwakeRetryDelay spaces re-taking an assertion whose holder died, so a
// holder that cannot stay up is retried at a bounded rate rather than in a
// tight loop. Tests shorten it.
var keepAwakeRetryDelay = 5 * time.Second

// keepAwake holds one idle-sleep assertion while it is wanted. It has no lock
// of its own: RunManager calls it only under m.mu. resync re-evaluates the
// assertion under that lock; it runs after an assertion ends, so one that
// ended on its own mid-run is replaced without waiting for the next run to
// start or finish.
type keepAwake struct {
	release func()
	done    <-chan struct{}
	resync  func()
}

// set takes or drops the assertion so that it is held exactly when want is
// true and the platform supports one. An assertion whose holder died is
// replaced on the next call that still wants one.
func (k *keepAwake) set(want bool) {
	if k.release != nil && k.done != nil {
		select {
		case <-k.done:
			slog.Warn("keep_awake: the sleep assertion ended on its own; taking a new one if runs are still active")
			k.release, k.done = nil, nil
		default:
		}
	}
	held := k.release != nil
	switch {
	case want && !held:
		hold := newSleepHold
		if hold == nil {
			return
		}
		release, done, err := hold()
		if err != nil {
			slog.Warn("keep_awake: could not hold a sleep assertion; the machine may sleep during runs", "error", err)
			return
		}
		k.release, k.done = release, done
		if resync, delay := k.resync, keepAwakeRetryDelay; resync != nil && done != nil {
			go func() {
				<-done
				time.AfterFunc(delay, resync)
			}()
		}
		slog.Info("keep_awake: holding an idle-sleep assertion while runs are active")
	case !want && held:
		k.release()
		k.release, k.done = nil, nil
		slog.Info("keep_awake: released the idle-sleep assertion; no run is active")
	}
}

// syncKeepAwakeLocked holds the assertion exactly while keep_awake is on and
// at least one run is executing or parked. Callers must hold m.mu.
func (m *RunManager) syncKeepAwakeLocked() {
	m.keepAwake.set(m.keepAwakeEnabled && !m.shuttingDown.Load() && len(m.executors) > 0)
}
