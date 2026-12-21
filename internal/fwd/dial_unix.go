//go:build !windows

package fwd

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"syscall"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func isAddrFamilyUnavailable(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) ||
		errors.Is(err, syscall.EPROTONOSUPPORT) ||
		errors.Is(err, syscall.EADDRNOTAVAIL)
}

func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

func cleanUnixSock(sockPath string) (string, error) {
	if sockPath == "" || !filepath.IsAbs(sockPath) {
		return "", proto.BadInputf("unix socket path %q must be absolute", sockPath)
	}
	clean := filepath.Clean(sockPath)
	if clean == filepath.Dir(clean) {
		return "", proto.BadInputf("invalid unix socket path %q", sockPath)
	}
	return clean, nil
}

func dialUnix(ctx context.Context, sockPath string) (net.Conn, error) {
	clean, err := cleanUnixSock(sockPath)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Control: sys.TuneUnixControl}
	return d.DialContext(ctx, "unix", clean)
}

func dialNamedPipe(context.Context, string) (net.Conn, error) {
	return nil, proto.BadInputf("named pipes are only supported on Windows")
}

func listenUnix(sockPath string) (net.Listener, error) {
	clean, err := cleanUnixSock(sockPath)
	if err != nil {
		return nil, err
	}
	_, ln, err := sys.ListenUnixSocketInDir(filepath.Dir(clean), filepath.Base(clean))
	if errors.Is(err, sys.ErrNotUnixSocket) {
		return nil, proto.BadInputf("refusing to overwrite non-socket %s", sockPath)
	}
	return ln, err
}
