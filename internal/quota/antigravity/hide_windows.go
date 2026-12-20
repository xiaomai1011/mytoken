//go:build windows

package antigravity

import (
	"os/exec"
	"syscall"
)

// createNoWindow is Windows' CREATE_NO_WINDOW process creation flag. A GUI
// binary (built with -H=windowsgui) starts console children without a console;
// this flag keeps the child from allocating a new visible console window.
const createNoWindow = 0x08000000

// hideConsoleWindow prevents a console window from flashing when the
// background CLI runs from a GUI process.
func hideConsoleWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
