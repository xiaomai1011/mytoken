//go:build windows

package antigravity

import (
	"os/exec"
	"testing"
)

func TestHideConsoleWindowSetsFlags(t *testing.T) {
	cmd := exec.Command("cmd")
	hideConsoleWindow(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags = %#x, want CREATE_NO_WINDOW bit set", cmd.SysProcAttr.CreationFlags)
	}
}
