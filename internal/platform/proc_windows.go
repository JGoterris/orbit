//go:build windows

package platform

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const stillActive = 259

// PidAlive reports whether a process with this pid is running.
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// access denied means it exists but is not ours
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code == stillActive
}

// KillTree ends a process and everything it spawned. Windows has no signals nor groups: on SIGKILL it forces
// termination with `taskkill /T /F`, while graceful signals first try CTRL_BREAK_EVENT and `taskkill /T` without `/F`.
func KillTree(pid int, sig syscall.Signal) bool {
	if pid <= 0 {
		return false
	}
	taskkill := func(force bool) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		args := []string{"/T"}
		if force {
			args = append(args, "/F")
		}
		args = append(args, "/PID", strconv.Itoa(pid))
		cmd := exec.CommandContext(ctx, "taskkill", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		return cmd.Run() == nil
	}
	if sig == syscall.SIGKILL {
		return taskkill(true)
	}
	if windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)) == nil {
		return true
	}
	return taskkill(false)
}

// TreeAlive cannot see orphans on Windows, so it is "the leader is alive".
func TreeAlive(pid int) bool { return PidAlive(pid) }

// SetDetached gives the command its own process group and no console window.
func SetDetached(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
	c.SysProcAttr.HideWindow = true
}

// SetVerbatimArgs makes the command line argv joined by spaces, without Go's quoting on the arguments (see
// ShellCommand), while still quoting argv[0] when it contains whitespace.
func SetVerbatimArgs(c *exec.Cmd, argv []string) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	if len(argv) == 0 {
		c.SysProcAttr.CmdLine = ""
		return
	}
	parts := make([]string, len(argv))
	copy(parts, argv)
	if strings.ContainsAny(parts[0], " \t") && !(strings.HasPrefix(parts[0], `"`) && strings.HasSuffix(parts[0], `"`)) {
		parts[0] = `"` + parts[0] + `"`
	}
	c.SysProcAttr.CmdLine = strings.Join(parts, " ")
}
