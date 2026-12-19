//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

func ignoreSIGPIPE() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

func redirectDaemonStderr() {}
