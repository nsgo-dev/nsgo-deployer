package argocd

import (
	"os/exec"
	"strconv"

	"github.com/nsgo-dev/nsgo-deployer/internal/noconsole"
)

// killTree makes a cancel end git and everything it started: a transport that lives on would finish a push nobody waits for.
func killTree(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		noconsole.Set(kill)
		_ = kill.Run()
		return cmd.Process.Kill()
	}
}
