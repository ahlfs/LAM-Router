//go:build unix

package webdriver

import (
	"os"
	"os/exec"
	"syscall"
)

// startDetached gives the browser its own session, so the router's process
// group is not the browser's group.
func startDetached(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// stopGracefully asks the process to exit. Chromium flushes its cookie database
// on a clean exit, so this is what keeps a signed-in profile usable.
func stopGracefully(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// stopForcibly ends the process without asking.
func stopForcibly(p *os.Process) error { return p.Signal(syscall.SIGKILL) }
