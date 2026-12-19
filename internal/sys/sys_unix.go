//go:build darwin || linux

package sys

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxSunPathLen    = 103
	unixSockBufBytes = 256 << 10
)

func tuneUnixListenControl(_, _ string, raw syscall.RawConn) error {
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, unixSockBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, unixSockBufBytes)
		platformTuneUnixListenFD(int(fd))
	})
	return nil
}

func TuneUnixControl(_, _ string, raw syscall.RawConn) error {
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, unixSockBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, unixSockBufBytes)
	})
	return nil
}

func TuneUnixConn(c net.Conn) {
	if uc, ok := c.(*net.UnixConn); ok {
		_ = uc.SetReadBuffer(unixSockBufBytes)
		_ = uc.SetWriteBuffer(unixSockBufBytes)
	}
}

func DefaultStateDir() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" && filepath.IsAbs(v) {
		return filepath.Join(v, "yo")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "yo")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("yo-%d-state", os.Getuid()))
}

func DefaultSocketPath() string {
	return filepath.Join(fmt.Sprintf("/tmp/yo-%d", os.Getuid()), "yo.sock")
}

func IsBrokenPipeErr(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe)
}

func IsPeerGoneErr(err error) bool {
	return IsBrokenPipeErr(err) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ETIMEDOUT)
}

func IsTerminal(fd int) bool {
	if fd < 0 {
		return false
	}
	_, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	return err == nil
}

func GetTerminalSize(fd int) (uint16, uint16, bool) {
	if fd < 0 {
		return 0, 0, false
	}
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil || ws.Row == 0 || ws.Col == 0 {
		return 0, 0, false
	}
	return ws.Row, ws.Col, true
}

func MakeRaw(fd int) (func(), error) {
	saved, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return nil, err
	}
	raw := *saved
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &raw); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		_ = unix.IoctlSetTermios(fd, ioctlWriteTermios, saved)
	}), nil
}

func replaceFileAtomic(tmpName, path string) error {
	return os.Rename(tmpName, path)
}

func CheckDirOwned(dir string, uid int) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open socket dir %s: %w", dir, err)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat socket dir %s: %w", dir, err)
	}
	if st.Uid != uint32(uid) {
		return fmt.Errorf("socket dir %s: owned by uid %d, want %d", dir, st.Uid, uid)
	}
	return nil
}

func EnsurePrivateDirOwned(dir string, uid int) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open private dir %s: %w", dir, err)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("open private dir %s: %w", dir, err)
	}
	if st.Uid != uint32(uid) {
		return fmt.Errorf("open private dir %s: owned by uid %d, want %d", dir, st.Uid, uid)
	}
	if st.Mode&0o077 != 0 {
		if err := syscall.Fchmod(fd, 0o700); err != nil {
			return fmt.Errorf("chmod 0700 %s: %w", dir, err)
		}
	}
	return nil
}

func isStaleUnixSocket(sockPath string) bool {
	st, err := os.Lstat(sockPath)
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return false
	}
	conn, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).DialContext(context.Background(), "unix", sockPath)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func chmodUnixSocketNoFollow(dir, sockName string) error {
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, sockName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("socket path %q is not a socket", filepath.Join(dir, sockName))
	}
	if st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("socket path %q owned by uid %d", filepath.Join(dir, sockName), st.Uid)
	}
	if st.Mode&0o777 == 0o600 {
		return nil
	}
	return platformChmodUnixSocket(dirFD, sockName, 0o600)
}

var ErrNotUnixSocket = errors.New("not a unix socket")

func ListenUnixSocketInDir(dir, sockName string) (sockPath string, ln *net.UnixListener, err error) {
	if sockName == "" || strings.ContainsAny(sockName, "/\x00") {
		return "", nil, fmt.Errorf("invalid socket name %q", sockName)
	}
	sockPath = filepath.Join(dir, sockName)
	if len(sockPath) > maxSunPathLen {
		return "", nil, fmt.Errorf("unix socket path %q exceeds %d bytes", sockPath, maxSunPathLen)
	}
	lc := net.ListenConfig{Control: tuneUnixListenControl}
	rawLn, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil && errors.Is(err, syscall.EADDRINUSE) {
		if st, lerr := os.Lstat(sockPath); lerr == nil && st.Mode()&os.ModeSocket == 0 {
			return "", nil, fmt.Errorf("%w: %s", ErrNotUnixSocket, sockPath)
		}
		if isStaleUnixSocket(sockPath) && os.Remove(sockPath) == nil {
			rawLn, err = lc.Listen(context.Background(), "unix", sockPath)
		}
	}
	if err != nil {
		return "", nil, err
	}
	if err := chmodUnixSocketNoFollow(dir, sockName); err != nil {
		_ = rawLn.Close()
		return "", nil, err
	}
	return sockPath, rawLn.(*net.UnixListener), nil
}

func NewPgidCmd(ctx context.Context, dir string, env []string, prog string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if ctx.Done() != nil {
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		cmd.WaitDelay = time.Second
	}
	return cmd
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
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
	defer unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return fn()
}
