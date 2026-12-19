//go:build linux

package sys

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	ioctlReadTermios  = unix.TCGETS
	ioctlWriteTermios = unix.TCSETS
)

func StatTimes(st *syscall.Stat_t) (atime, mtime, ctime syscall.Timespec) {
	return st.Atim, st.Mtim, st.Ctim
}

const peerTCPUserTimeoutMs = 30_000

func TunePeerTCPControl(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, peerTCPUserTimeoutMs)
	})
	return nil
}

func platformTuneUnixListenFD(fd int) {
	_ = unix.Fchmod(fd, 0o600)
}

func platformChmodUnixSocket(dirFD int, sockName string, mode uint32) error {
	err := unix.Fchmodat(dirFD, sockName, mode, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	fd, oerr := unix.Openat(dirFD, sockName, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if oerr != nil {
		return oerr
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if serr := unix.Fstat(fd, &st); serr != nil {
		return serr
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return fmt.Errorf("socket path %q is not a socket", sockName)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("socket path %q owned by uid %d", sockName, st.Uid)
	}
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), mode)
}
