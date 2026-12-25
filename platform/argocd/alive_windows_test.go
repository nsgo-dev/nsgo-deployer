package argocd

import "syscall"

func alive(pid int) bool {
	const queryLimitedInformation, stillActive = 0x1000, 259
	p, err := syscall.OpenProcess(queryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = syscall.CloseHandle(p) }()
	var code uint32
	return syscall.GetExitCodeProcess(p, &code) == nil && code == stillActive
}
