//go:build !windows

package login

import "os/exec"

func noConsole(*exec.Cmd) {}
