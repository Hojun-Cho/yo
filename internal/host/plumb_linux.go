//go:build linux && !android

package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const plumbLaunchGrace = 2 * time.Second

func (d *Server) platformPlumb(ctx context.Context, kind proto.PlumbKind, target string, reveal bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sess, ok := sys.LinuxGUISession()
	if !ok {
		return errors.New("no graphical session active")
	}
	env := sys.LinuxSessionEnv(sess)
	xdgOpen := sys.LookPathInEnv("xdg-open", env)
	if xdgOpen == "" {
		return fmt.Errorf("xdg-open not installed: %w", &exec.Error{Name: "xdg-open", Err: exec.ErrNotFound})
	}

	arg := target
	if kind == proto.PlumbPath && reveal {
		arg = filepath.Dir(target)
	}
	// Keep Stdout and Stderr nil (/dev/null) so long-lived GUI children do not
	// inherit pipes, and do not bind cmd to ctx so detaching keeps the app alive.
	cmd := sys.NewPgidCmd(context.Background(), sess.HomeDir, env, xdgOpen, arg)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("xdg-open: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(plumbLaunchGrace)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("xdg-open: %w", err)
		}
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
