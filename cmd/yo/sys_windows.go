//go:build windows

package main

import (
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func ignoreSIGPIPE() {}

const winDaemonLogMaxBytes = 2 << 20

var (
	procGetConsoleWindow = sys.ModKernel32.NewProc("GetConsoleWindow")
	procIsWindowVisible  = sys.ModUser32.NewProc("IsWindowVisible")
)

func stderrNeedsLogFile() bool {
	h, err := windows.GetStdHandle(windows.STD_ERROR_HANDLE)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		return true
	}
	ft, err := windows.GetFileType(h)
	if err != nil || ft == windows.FILE_TYPE_UNKNOWN {
		return true
	}
	if ft == windows.FILE_TYPE_CHAR {
		var mode uint32
		if windows.GetConsoleMode(h, &mode) != nil {
			return true
		}
		hwnd, _, _ := procGetConsoleWindow.Call()
		if hwnd == 0 {
			return true
		}
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		return vis == 0
	}
	return false
}

func openWinDaemonLog(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(stateDir, "yod.log")
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if fi, err := os.Stat(p); err == nil && fi.Size() >= winDaemonLogMaxBytes {
		flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	return os.OpenFile(p, flags, 0o600)
}

func redirectDaemonStderr() {
	if !stderrNeedsLogFile() {
		return
	}
	f, err := openWinDaemonLog(sys.DefaultStateDir())
	if err != nil {
		return
	}
	_ = windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(f.Fd()))
	os.Stderr = f
	log.SetOutput(f)
}
