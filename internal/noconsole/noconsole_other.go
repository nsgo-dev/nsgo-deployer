//go:build !windows

// Package noconsole starts command line tools without a console window of their own.
package noconsole

import "os/exec"

// Set does nothing here: only Windows opens a console window for a command line tool.
func Set(*exec.Cmd) {}
