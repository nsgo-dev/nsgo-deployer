//go:build !windows

package argocd

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// killTree makes a cancel end git and everything it started: a transport that lives on would finish a push nobody waits for. A session of its own also has no terminal, so a program that wants to ask there fails instead of waiting.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
