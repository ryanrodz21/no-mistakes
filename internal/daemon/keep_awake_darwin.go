//go:build darwin

package daemon

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// caffeinatePath is absolute because the daemon's PATH comes from a login-shell
// probe and caffeinate ships with macOS at this location.
const caffeinatePath = "/usr/bin/caffeinate"

// platformSleepHold runs `caffeinate -i -w <daemon pid>`: -i prevents idle
// system sleep (the display may still sleep), and -w ends the assertion when
// the daemon exits for any reason, including a crash or SIGKILL, so a dead
// daemon can never leave the Mac awake. Its own process group keeps a signal
// sent to the daemon's group from ending it early; cmd.Dir is / so it is never
// mistaken for a process running inside a run worktree.
func platformSleepHold() (func(), <-chan struct{}, error) {
	cmd := exec.Command(caffeinatePath, "-i", "-w", strconv.Itoa(os.Getpid()))
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	release := func() {
		_ = cmd.Process.Kill()
		<-done
	}
	return release, done, nil
}
