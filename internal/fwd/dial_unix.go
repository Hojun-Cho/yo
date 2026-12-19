//go:build !windows

package fwd

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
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

func isWithinDir(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

func isProtectedUnixSock(clean, protDir string) bool {
	protDir = filepath.Clean(protDir)
	if isWithinDir(clean, protDir) {
		return true
	}
	if pfi, err := os.Stat(protDir); err == nil {
		if dfi, err := os.Stat(filepath.Dir(clean)); err == nil && os.SameFile(pfi, dfi) {
			return true
		}
	}
	if cfi, err := os.Stat(clean); err == nil {
		for _, name := range []string{"yo.sock", "nfs.sock"} {
			if pfi, err := os.Stat(filepath.Join(protDir, name)); err == nil && os.SameFile(cfi, pfi) {
				return true
			}
		}
	}
	return false
}

func dialUnix(ctx context.Context, sockPath string) (net.Conn, error) {
	clean, err := cleanUnixSock(sockPath)
	if err != nil {
		return nil, err
	}
	if isProtectedUnixSock(clean, filepath.Dir(sys.DefaultSocketPath())) {
		return nil, proto.BadInputf("refusing protected socket %q", sockPath)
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
