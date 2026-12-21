//go:build darwin && !ios

package cpu

/*
#include <pwd.h>
#include <string.h>
#include <sys/ioctl.h>

static int yoDarwinUserShell(uid_t uid, char *buf, size_t buflen) {
	struct passwd pwd;
	struct passwd *res = NULL;
	char pwbuf[4096];
	if (getpwuid_r(uid, &pwd, pwbuf, sizeof(pwbuf), &res) != 0 || res == NULL || pwd.pw_shell == NULL || pwd.pw_shell[0] == '\0') {
		return -1;
	}
	size_t n = strlen(pwd.pw_shell);
	if (n + 1 > buflen) {
		return -1;
	}
	memcpy(buf, pwd.pw_shell, n + 1);
	return 0;
}

static int yoDarwinPTYName(int fd, char *buf) {
	return ioctl(fd, TIOCPTYGNAME, buf);
}
*/
import "C"

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func darwinUserLoginShell(uid int) string {
	var buf [512]C.char
	if C.yoDarwinUserShell(C.uid_t(uid), &buf[0], C.size_t(len(buf))) == 0 {
		if s := strings.TrimSpace(C.GoString(&buf[0])); s != "" {
			return s
		}
	}
	if s := strings.TrimSpace(os.Getenv("SHELL")); s != "" {
		return s
	}
	return "/bin/zsh"
}

func platformOpenPTY(rows, cols uint16) (*os.File, *os.File, error) {
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/ptmx: %w", err)
	}
	if err := unix.IoctlSetInt(mfd, unix.TIOCPTYGRANT, 0); err != nil {
		_ = unix.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCPTYGRANT: %w", err)
	}
	if err := unix.IoctlSetInt(mfd, unix.TIOCPTYUNLK, 0); err != nil {
		_ = unix.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCPTYUNLK: %w", err)
	}
	var nameBuf [128]C.char
	if rc, err := C.yoDarwinPTYName(C.int(mfd), &nameBuf[0]); rc != 0 {
		_ = unix.Close(mfd)
		return nil, nil, fmt.Errorf("TIOCPTYGNAME: %w", err)
	}
	slavePath := C.GoString(&nameBuf[0])
	sfd, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(mfd)
		return nil, nil, fmt.Errorf("open %s: %w", slavePath, err)
	}
	master := os.NewFile(uintptr(mfd), "pty-master")
	slave := os.NewFile(uintptr(sfd), slavePath)
	if rows > 0 && cols > 0 {
		_ = setWinsize(master, rows, cols)
	}
	return master, slave, nil
}

func darwinSystemPaths() []string {
	var dirs []string
	addFile := func(p string) {
		b, err := os.ReadFile(p)
		if err != nil {
			return
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if d := strings.TrimSpace(line); d != "" && !strings.HasPrefix(d, "#") {
				dirs = append(dirs, d)
			}
		}
	}
	addFile("/etc/paths")
	if ents, err := os.ReadDir("/etc/paths.d"); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				addFile(filepath.Join("/etc/paths.d", e.Name()))
			}
		}
	}
	if len(dirs) == 0 {
		return []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	}
	return dirs
}

func platformBuildCPUCommand(spec spawnSpec, ptySlave *os.File) (*exec.Cmd, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	shell := darwinUserLoginShell(os.Getuid())
	baseDirs := append(filepath.SplitList(os.Getenv("PATH")), "/opt/homebrew/bin", "/usr/local/bin")
	baseDirs = append(baseDirs, darwinSystemPaths()...)
	pathVal := sys.BuildUserPath(u.HomeDir, []string{".local/bin", "go/bin", "bin"}, baseDirs)
	envVars := []string{
		"HOME=" + sys.SanitizeEnvValue(u.HomeDir),
		"USER=" + sys.SanitizeEnvValue(u.Username),
		"LOGNAME=" + sys.SanitizeEnvValue(u.Username),
		"PATH=" + pathVal,
		"LC_CTYPE=UTF-8",
	}
	if tmp := strings.TrimSpace(os.Getenv("TMPDIR")); tmp != "" {
		envVars = append(envVars, "TMPDIR="+sys.SanitizeEnvValue(tmp))
	}
	return buildUnixCPUCommand(spec, u.HomeDir, shell, envVars, ptySlave)
}
