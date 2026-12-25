//go:build linux && !mips && !mipsle && !mips64 && !mips64le

package main

import "syscall"

// syscall's frozen API lacks these Linux syscall numbers (MIPS uses
// different numbers). Open while the leader is still ours to reap.
func openGroup(pid int) int {
	const pidfdOpen = 434
	fd, _, err := syscall.Syscall(pidfdOpen, uintptr(pid), 0, 0)
	if err != 0 {
		return -1
	}
	return int(fd)
}

func signalGroupFD(fd int, sig syscall.Signal) error {
	const (
		pidfdSendSignal         = 424
		pidfdSignalProcessGroup = 1 << 2 // Linux 6.9+
	)
	_, _, err := syscall.Syscall6(pidfdSendSignal, uintptr(fd), uintptr(sig), 0, pidfdSignalProcessGroup, 0, 0)
	if err != 0 {
		return err
	}
	return nil
}
