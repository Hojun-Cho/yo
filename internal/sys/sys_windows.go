//go:build windows

package sys

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	winTCPMaxRT           = 5
	peerTCPDropTimeoutSec = 30
)

func TunePeerTCPControl(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_TCP, winTCPMaxRT, peerTCPDropTimeoutSec)
	})
	return nil
}

func DefaultStateDir() string {
	if v := os.Getenv("LOCALAPPDATA"); v != "" && filepath.IsAbs(v) {
		return filepath.Join(v, "yo")
	}
	if d, err := os.UserConfigDir(); err == nil && d != "" {
		return filepath.Join(d, "yo")
	}
	return filepath.Join(os.TempDir(), "yo")
}

func DefaultSocketPath() string {
	name := "user"
	if u, err := user.Current(); err == nil && u.Uid != "" {
		name = u.Uid
	}
	return `\\.\pipe\yo-` + name
}

var (
	ModKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	ModUser32   = windows.NewLazySystemDLL("user32.dll")
)

func replaceFileAtomic(tmpName, path string) error {
	from16, err := windows.UTF16PtrFromString(FixLongWinPath(tmpName))
	if err != nil {
		return err
	}
	to16, err := windows.UTF16PtrFromString(FixLongWinPath(path))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from16, to16, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func FixLongWinPath(p string) string {
	if !filepath.IsAbs(p) {
		return p
	}
	clean := filepath.Clean(p)
	if len(clean) < 248 || strings.HasPrefix(clean, `\\?\`) || strings.HasPrefix(clean, `\\.\`) {
		return p
	}
	if rest, ok := strings.CutPrefix(clean, `\\`); ok {
		return `\\?\UNC\` + rest
	}
	return `\\?\` + clean
}

var ErrNotUnixSocket = errors.New("not a unix socket")

func ListenUnixSocketInDir(dir, sockName string) (string, *net.UnixListener, error) {
	if sockName == "" || strings.ContainsAny(sockName, "/\\\x00") {
		return "", nil, fmt.Errorf("invalid socket name %q", sockName)
	}
	sockPath := filepath.Join(dir, sockName)
	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return "", nil, fmt.Errorf("%w: %s", ErrNotUnixSocket, sockPath)
		}
		if c, perr := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(context.Background(), "unix", sockPath); perr == nil {
			_ = c.Close()
			return "", nil, fmt.Errorf("unix socket %s is already in use: %w", sockPath, windows.WSAEADDRINUSE)
		} else if !errors.Is(perr, windows.WSAECONNREFUSED) && !errors.Is(perr, os.ErrNotExist) {
			return "", nil, fmt.Errorf("probe unix socket %s: %w", sockPath, perr)
		}
		if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	var lc net.ListenConfig
	rawLn, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		return "", nil, err
	}
	if err := restrictUnixSocketDACL(sockPath); err != nil {
		_ = rawLn.Close()
		_ = os.Remove(sockPath)
		return "", nil, err
	}
	return sockPath, rawLn.(*net.UnixListener), nil
}

func restrictUnixSocketDACL(sockPath string) error {
	sddl, err := CurrentUserSDDL()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("parse socket SDDL: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("extract socket DACL: %w", cmp.Or(err, errors.New("nil DACL")))
	}
	pathUTF16, err := windows.UTF16PtrFromString(FixLongWinPath(sockPath))
	if err != nil {
		return fmt.Errorf("encode socket path %s: %w", sockPath, err)
	}
	// AF_UNIX sockets are reparse points; open without following and restrict by handle.
	h, err := windows.CreateFile(
		pathUTF16,
		windows.WRITE_DAC|windows.READ_CONTROL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return fmt.Errorf("open socket %s for DACL: %w", sockPath, err)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("stat socket %s: %w", sockPath, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return fmt.Errorf("%w: %s", ErrNotUnixSocket, sockPath)
	}
	err = windows.SetSecurityInfo(
		h,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	runtime.KeepAlive(sd)
	if err != nil {
		return fmt.Errorf("set socket DACL %s: %w", sockPath, err)
	}
	return nil
}

func IsTerminal(fd int) bool {
	if fd < 0 {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(fd), &mode) == nil
}

func GetTerminalSize(fd int) (uint16, uint16, bool) {
	tryHandle := func(h windows.Handle) (uint16, uint16, bool) {
		var info windows.ConsoleScreenBufferInfo
		if err := windows.GetConsoleScreenBufferInfo(h, &info); err != nil {
			return 0, 0, false
		}
		cols := int(info.Window.Right-info.Window.Left) + 1
		rows := int(info.Window.Bottom-info.Window.Top) + 1
		if cols <= 0 || rows <= 0 {
			return 0, 0, false
		}
		return uint16(rows), uint16(cols), true
	}
	if fd >= 0 {
		if r, c, ok := tryHandle(windows.Handle(fd)); ok {
			return r, c, true
		}
	}
	return tryHandle(windows.Handle(os.Stdout.Fd()))
}

func MakeRaw(fd int) (func(), error) {
	if fd < 0 {
		return nil, errors.New("invalid console fd")
	}
	inH := windows.Handle(fd)
	var oldIn uint32
	if err := windows.GetConsoleMode(inH, &oldIn); err != nil {
		return nil, err
	}
	rawIn := (oldIn &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT)) | windows.ENABLE_VIRTUAL_TERMINAL_INPUT | windows.ENABLE_WINDOW_INPUT
	if err := windows.SetConsoleMode(inH, rawIn); err != nil {
		return nil, err
	}
	outH := windows.Handle(os.Stdout.Fd())
	var oldOut uint32
	hasOut := windows.GetConsoleMode(outH, &oldOut) == nil
	if hasOut {
		_ = windows.SetConsoleMode(outH, oldOut|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
	return sync.OnceFunc(func() {
		_ = windows.SetConsoleMode(inH, oldIn)
		if hasOut {
			_ = windows.SetConsoleMode(outH, oldOut)
		}
	}), nil
}

func IsBrokenPipeErr(err error) bool {
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA)
}

func IsPeerGoneErr(err error) bool {
	return IsBrokenPipeErr(err) ||
		errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) ||
		errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.WSAECONNABORTED) ||
		errors.Is(err, windows.WSAETIMEDOUT)
}

func CurrentUserSDDL() (string, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || tu.User.Sid == nil || !tu.User.Sid.IsValid() {
		return "", fmt.Errorf("read current user SID: %w", cmp.Or(err, errors.New("invalid SID")))
	}
	return fmt.Sprintf("D:P(A;;GA;;;%s)(A;;GA;;;SY)(A;;GA;;;BA)", tu.User.Sid.String()), nil
}

func WithFileLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		return err
	}
	defer windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	return fn()
}
