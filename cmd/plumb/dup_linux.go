//go:build linux

package main

import "syscall"

func dupStdin(fd int) error {
	return syscall.Dup3(fd, 0, 0)
}
