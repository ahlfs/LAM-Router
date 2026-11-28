//go:build windows

package webdriver

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// CREATE_NEW_PROCESS_GROUP keeps a Ctrl-C sent to the router's console from
// reaching the browser.
const createNewProcessGroup = 0x00000200

// startDetached gives the browser a process group of its own. A Windows
// process cannot leave the tree of its parent the way setsid does, so the
// launcher is what keeps the browser alive; this flag only isolates signals.
func startDetached(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// stopGracefully asks the browser to close. Windows has no SIGTERM, so the
// request is made through taskkill without /F, which sends WM_CLOSE to the
// window. Chromium flushes its cookie database on a clean close, so this is
// what keeps a signed-in profile usable.
func stopGracefully(p *os.Process) error {
	if err := exec.Command("taskkill", "/PID", strconv.Itoa(p.Pid), "/T").Run(); err == nil {
		return nil
	}
	return p.Kill()
}

// stopForcibly ends the process without asking.
func stopForcibly(p *os.Process) error { return p.Kill() }
