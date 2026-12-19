//go:build darwin

package main

import "syscall"

func dupStdin(fd int) error {
	return syscall.Dup2(fd, 0)
}
