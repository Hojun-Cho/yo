//go:build windows

package fwd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/tailscale/go-winio"
	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func isAddrFamilyUnavailable(err error) bool {
	return errors.Is(err, windows.WSAEAFNOSUPPORT) ||
		errors.Is(err, windows.WSAEPROTONOSUPPORT) ||
		errors.Is(err, windows.WSAEADDRNOTAVAIL)
}

func isConnRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED)
}

func resolveWinUnixPath(sockPath string) (string, error) {
	if sockPath == "" {
		return "", proto.BadInputf("empty unix socket path")
	}
	if strings.HasPrefix(sockPath, "/") {
		p, err := wirepath.WinWireToOS(sockPath)
		if err != nil {
			return "", proto.BadInputf("%v", err)
		}
		sockPath = p
	}
	if !filepath.IsAbs(sockPath) {
		return "", proto.BadInputf("unix socket path %q must be absolute", sockPath)
	}
	clean := filepath.Clean(sockPath)
	if clean == filepath.Dir(clean) {
		return "", proto.BadInputf("invalid unix socket path %q", sockPath)
	}
	return clean, nil
}

func dialUnix(ctx context.Context, sockPath string) (net.Conn, error) {
	p, err := resolveWinUnixPath(sockPath)
	if err != nil {
		return nil, err
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", p)
	if err != nil {
		if _, lerr := os.Lstat(p); errors.Is(lerr, os.ErrNotExist) {
			return nil, lerr
		}
		return nil, err
	}
	return c, nil
}

func dialNamedPipe(ctx context.Context, path string) (net.Conn, error) {
	if strings.EqualFold(path, sys.DefaultSocketPath()) || strings.HasPrefix(strings.ToLower(path), `\\.\pipe\yo-`) {
		return nil, proto.BadInputf("refusing protected pipe %q", path)
	}
	c, err := winio.DialPipeAccessImpLevel(ctx, path, windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelIdentification)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return nil, fmt.Errorf("%w: %v", os.ErrNotExist, err)
		}
		return nil, err
	}
	return c, nil
}

func listenUnix(rawPath string) (net.Listener, error) {
	osPath, err := resolveWinUnixPath(rawPath)
	if err != nil {
		return nil, err
	}
	_, ln, err := sys.ListenUnixSocketInDir(filepath.Dir(osPath), filepath.Base(osPath))
	if errors.Is(err, sys.ErrNotUnixSocket) {
		return nil, proto.BadInputf("refusing to overwrite non-socket %s", rawPath)
	}
	return ln, err
}
