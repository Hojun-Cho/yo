//go:build windows

package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/proto"
)

var (
	modShell32                  = windows.NewLazySystemDLL("shell32.dll")
	procILCreateFromPathW       = modShell32.NewProc("ILCreateFromPathW")
	procILFree                  = modShell32.NewProc("ILFree")
	procSHOpenFolderSelectItems = modShell32.NewProc("SHOpenFolderAndSelectItems")
)

func (*Server) platformPlumb(_ context.Context, _ proto.PlumbKind, target string, reveal bool) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err == nil || errors.Is(err, syscall.Errno(windows.S_FALSE)) {
		defer windows.CoUninitialize()
	}

	t16, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	if reveal {
		pidl, _, _ := procILCreateFromPathW.Call(uintptr(unsafe.Pointer(t16)))
		if pidl != 0 {
			defer procILFree.Call(pidl)
			hr, _, _ := procSHOpenFolderSelectItems.Call(pidl, 0, 0, 0)
			if int32(hr) >= 0 {
				return nil
			}
		}
		if strings.ContainsAny(target, "\"\r\n\x00") {
			return proto.BadInputf("open reveal path %q contains invalid characters", target)
		}
		quoted := target
		if n := len(target) - len(strings.TrimRight(target, `\`)); n > 0 {
			quoted += strings.Repeat(`\`, n)
		}
		cmd := exec.Command("explorer.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine: `explorer.exe /select,"` + quoted + `"`,
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		if cmd.Process != nil {
			_ = cmd.Process.Release()
		}
		return nil
	}

	verb16, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	if err := windows.ShellExecute(0, verb16, t16, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return fmt.Errorf("ShellExecute(%q): %w", target, err)
	}
	return nil
}
