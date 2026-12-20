//go:build !windows

package antigravity

import "os/exec"

// hideConsoleWindow is a no-op on platforms without console window flashing.
func hideConsoleWindow(*exec.Cmd) {}
