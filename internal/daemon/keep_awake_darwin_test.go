//go:build darwin

package daemon

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// assertionHeldForThisProcess reads the power manager's own list, so it proves
// the assertion macOS enforces rather than only that a process started.
func assertionHeldForThisProcess(t *testing.T) bool {
	t.Helper()
	out, err := exec.Command("/usr/bin/pmset", "-g", "assertions").Output()
	if err != nil {
		t.Skipf("pmset unavailable: %v", err)
	}
	return strings.Contains(string(out), "caffeinate asserting on behalf of Process ID "+strconv.Itoa(os.Getpid()))
}

func TestPlatformSleepHoldIsAnAssertionMacOSEnforces(t *testing.T) {
	if _, err := os.Stat(caffeinatePath); err != nil {
		t.Skipf("caffeinate unavailable: %v", err)
	}
	if assertionHeldForThisProcess(t) {
		t.Fatal("an assertion for this process exists before the hold")
	}
	release, done, err := platformSleepHold()
	if err != nil {
		t.Fatal(err)
	}
	if !assertionHeldForThisProcess(t) {
		release()
		t.Fatal("pmset does not list the idle-sleep assertion while it is held")
	}
	release()
	select {
	case <-done:
	default:
		t.Fatal("release returned before the holder exited")
	}
	if assertionHeldForThisProcess(t) {
		t.Fatal("the assertion outlived its release")
	}
}
