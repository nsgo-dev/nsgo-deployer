package login

import (
	"os/exec"
	"testing"
)

func TestNoConsole(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit")
	noConsole(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Error("the tool gets a console window")
	}
	if err := cmd.Run(); err != nil {
		t.Error(err)
	}
}
