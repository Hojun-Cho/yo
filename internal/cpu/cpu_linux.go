//go:build linux && !android

package cpu

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func platformOpenPTY(rows, cols uint16) (*os.File, *os.File, error) {
	mfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := unix.IoctlSetPointerInt(mfd, unix.TIOCSPTLCK, 0); err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCSPTLCK: %w", err)
	}
	ptn, err := unix.IoctlGetUint32(mfd, unix.TIOCGPTN)
	if err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCGPTN: %w", err)
	}
	ptsPath := fmt.Sprintf("/dev/pts/%d", ptn)
	sfd, err := syscall.Open(ptsPath, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		_ = syscall.Close(mfd)
		return nil, nil, fmt.Errorf("open %s: %w", ptsPath, err)
	}
	master := os.NewFile(uintptr(mfd), "pty-master")
	slave := os.NewFile(uintptr(sfd), ptsPath)
	if rows > 0 && cols > 0 {
		_ = setWinsize(master, rows, cols)
	}
	return master, slave, nil
}

func platformBuildCPUCommand(spec spawnSpec, ptySlave *os.File) (*exec.Cmd, error) {
	sess, shell, err := sys.LinuxUserSession()
	if err != nil {
		return nil, err
	}
	return buildUnixCPUCommand(spec, sess.HomeDir, shell, sys.LinuxSessionEnv(sess), ptySlave)
}
