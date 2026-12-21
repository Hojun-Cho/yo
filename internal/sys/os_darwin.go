//go:build darwin

package sys

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	ioctlReadTermios  = unix.TIOCGETA
	ioctlWriteTermios = unix.TIOCSETA
)

func StatTimes(st *syscall.Stat_t) (atime, mtime, ctime syscall.Timespec) {
	return st.Atimespec, st.Mtimespec, st.Ctimespec
}

const peerTCPDropTimeoutSec = 30

func TunePeerTCPControl(_, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_RXT_CONNDROPTIME, peerTCPDropTimeoutSec)
	})
	return nil
}

func platformTuneUnixListenFD(int) {}

func platformChmodUnixSocket(dirFD int, sockName string, mode uint32) error {
	return unix.Fchmodat(dirFD, sockName, mode, unix.AT_SYMLINK_NOFOLLOW)
}
