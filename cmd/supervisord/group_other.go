//go:build !linux || mips || mipsle || mips64 || mips64le

package main

import "syscall"

func openGroup(pid int) int                          { return -1 }
func signalGroupFD(fd int, sig syscall.Signal) error { return syscall.ENOSYS }
