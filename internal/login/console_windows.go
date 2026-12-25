package login

import (
	"os/exec"
	"syscall"
)

// createNoWindow is CREATE_NO_WINDOW, which package syscall does not name.
const createNoWindow = 0x08000000

// noConsole keeps a command line tool from opening a console window over an app that has none.
func noConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}
