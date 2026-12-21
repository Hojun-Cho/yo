//go:build !windows

package peer

import (
	"cmp"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func isAddrNotAvail(err error) bool {
	return errors.Is(err, syscall.EADDRNOTAVAIL)
}

func isTransientAcceptSyscall(err error) bool {
	return errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.EPROTO) ||
		errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.ENOMEM)
}

func dialLocalSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	if err := sys.CheckDirOwned(filepath.Dir(filepath.Clean(socketPath)), os.Getuid()); err != nil {
		return nil, err
	}
	d := net.Dialer{Control: sys.TuneUnixControl}
	return d.DialContext(ctx, "unix", socketPath)
}

func ListenLocal(socketPath string) (net.Listener, error) {
	sock := cmp.Or(socketPath, sys.DefaultSocketPath())
	if err := sys.EnsurePrivateDirOwned(filepath.Dir(sock), os.Getuid()); err != nil {
		return nil, err
	}
	_, ln, err := sys.ListenUnixSocketInDir(filepath.Dir(sock), filepath.Base(sock))
	if err != nil {
		return nil, err
	}
	return ln, nil
}
