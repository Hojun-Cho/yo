//go:build darwin && !ios

package host

import (
	"context"
	"errors"
	"os"
	"os/user"
	"strings"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func resolveDarwinAquaUser() (*user.User, bool) {
	fi, err := os.Stat("/dev/console")
	if err != nil {
		return nil, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid < 501 || os.Geteuid() != int(st.Uid) {
		return nil, false
	}
	u, err := user.Current()
	if err != nil {
		return nil, false
	}
	return u, true
}

func darwinAquaEnv(u *user.User) []string {
	env := []string{
		"HOME=" + sys.SanitizeEnvValue(u.HomeDir),
		"USER=" + sys.SanitizeEnvValue(u.Username),
		"LOGNAME=" + sys.SanitizeEnvValue(u.Username),
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"LC_CTYPE=UTF-8",
	}
	if lang := sys.SanitizeEnvValue(strings.TrimSpace(os.Getenv("LANG"))); lang != "" {
		env = append(env, "LANG="+lang)
	}
	if tmp := sys.SanitizeEnvValue(os.Getenv("TMPDIR")); tmp != "" {
		env = append(env, "TMPDIR="+tmp)
	}
	return env
}

const darwinPlumbTimeout = 15 * time.Second

func (*Server) platformPlumb(ctx context.Context, kind proto.PlumbKind, target string, reveal bool) error {
	u, ok := resolveDarwinAquaUser()
	if !ok {
		return errors.New("no graphical session active")
	}
	cctx, cancel := context.WithTimeout(ctx, darwinPlumbTimeout)
	defer cancel()

	args := []string{"--", target}
	if kind == proto.PlumbPath && reveal {
		args = []string{"-R", "--", target}
	}
	cmd := sys.NewPgidCmd(cctx, "", darwinAquaEnv(u), "/usr/bin/open", args...)
	_, stderr, err := runCmdBounded(cmd, 0, maxCmdStderrBytes)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return formatCmdErr("open", context.DeadlineExceeded, stderr)
		}
		return formatCmdErr("open", err, stderr)
	}
	return nil
}
