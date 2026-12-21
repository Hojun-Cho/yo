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

func isPipeNotFound(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}

func checkPipeHandleOwner(c net.Conn, socketPath string) error {
	fder, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return fmt.Errorf("inspect pipe %s: unsupported handle type %T", socketPath, c)
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(fder.Fd()), windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("inspect pipe %s: %w", socketPath, err)
	}
	if sd == nil {
		return fmt.Errorf("pipe %s has no security descriptor", socketPath)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return fmt.Errorf("read pipe %s owner: %w", socketPath, cmp.Or(err, errors.New("invalid SID")))
	}
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || tu.User.Sid == nil || !tu.User.Sid.IsValid() {
		return fmt.Errorf("read current user SID: %w", cmp.Or(err, errors.New("invalid SID")))
	}
	if owner.Equals(tu.User.Sid) || owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return nil
	}
	return fmt.Errorf("refusing pipe %s owned by %s", socketPath, owner.String())
}

func dialLocalSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	c, err := winio.DialPipeAccessImpLevel(ctx, socketPath, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL, winio.PipeImpLevelIdentification)
	if err != nil {
		if isPipeNotFound(err) {
			return nil, fmt.Errorf("%w: %v", os.ErrNotExist, err)
		}
		return nil, err
	}
	if err := checkPipeHandleOwner(c, socketPath); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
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
