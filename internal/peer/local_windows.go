//go:build windows

package peer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/tailscale/go-winio"
	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func isAddrNotAvail(err error) bool {
	return errors.Is(err, windows.WSAEADDRNOTAVAIL)
}

func isTransientAcceptSyscall(error) bool { return false }

func dialLocalSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	c, err := winio.DialPipeAccessImpLevel(ctx, socketPath, windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelIdentification)
	if err != nil && (errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)) {
		return nil, fmt.Errorf("%w: %v", os.ErrNotExist, err)
	}
	return c, err
}

func ListenLocal(socketPath string) (net.Listener, error) {
	sddl, err := sys.CurrentUserSDDL()
	if err != nil {
		return nil, err
	}
	sock := cmp.Or(socketPath, sys.DefaultSocketPath())
	return winio.ListenPipe(sock, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		MessageMode:        true,
		InputBufferSize:    64 << 10,
		OutputBufferSize:   64 << 10,
	})
}
