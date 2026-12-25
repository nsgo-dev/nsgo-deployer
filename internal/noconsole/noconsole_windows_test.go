package noconsole

import (
	"os/exec"
	"testing"
)

func TestSet(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit")
	Set(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Error("the tool gets a console window")
	}
	if err := cmd.Run(); err != nil {
		t.Error(err)
	}
}
