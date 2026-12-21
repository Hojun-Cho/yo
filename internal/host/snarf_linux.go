//go:build linux && !android

package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type linuxClipSpec struct {
	paste []string
	copy  []string
}

var (
	waylandClip = linuxClipSpec{
		paste: []string{"wl-paste", "--no-newline", "--type", "text"},
		copy:  []string{"wl-copy", "--type", "text/plain;charset=utf-8"},
	}
	x11Clip = linuxClipSpec{
		paste: []string{"xclip", "-selection", "clipboard", "-t", "UTF8_STRING", "-o"},
		copy:  []string{"xclip", "-selection", "clipboard", "-i"},
	}
)

func resolveLinuxClip(ctx context.Context) (*sys.LinuxSession, []string, linuxClipSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, linuxClipSpec{}, err
	}
	sess, ok := sys.LinuxGUISession()
	if !ok {
		return nil, nil, linuxClipSpec{}, errors.New("no graphical session active")
	}
	spec := x11Clip
	if sess.Wayland != "" {
		spec = waylandClip
	}
	return sess, sys.LinuxSessionEnv(sess), spec, nil
}

func isEmptyLinuxClipErr(stderr []byte) bool {
	msg := strings.ToLower(strings.TrimSpace(string(stderr)))
	if msg == "" {
		return true
	}
	for _, sub := range []string{"nothing is copied", "no selection", "no suitable type", "not available", "not owned"} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func platformSnarfRead(ctx context.Context) ([]byte, error) {
	sess, env, spec, err := resolveLinuxClip(ctx)
	if err != nil {
		return nil, err
	}
	bin := sys.LookPathInEnv(spec.paste[0], env)
	if bin == "" {
		return nil, fmt.Errorf("%s not installed: %w", spec.paste[0], &exec.Error{Name: spec.paste[0], Err: exec.ErrNotFound})
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := sys.NewPgidCmd(cctx, sess.HomeDir, env, bin, spec.paste[1:]...)
	stdout, stderr, err := runCmdBounded(cmd, proto.MaxSnarfBytes+1, maxCmdStderrBytes)
	if err != nil {
		if cctx.Err() == nil && len(stdout) == 0 && isEmptyLinuxClipErr(stderr) {
			if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == 1 {
				return nil, nil
			}
		}
		return nil, formatCmdErr(spec.paste[0], err, stderr)
	}
	return stdout, nil
}

func platformSnarfWrite(ctx context.Context, data []byte) error {
	sess, env, spec, err := resolveLinuxClip(ctx)
	if err != nil {
		return err
	}
	argv := spec.copy
	bin := sys.LookPathInEnv(argv[0], env)
	if bin == "" {
		return fmt.Errorf("%s not installed: %w", argv[0], &exec.Error{Name: argv[0], Err: exec.ErrNotFound})
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Keep Stdout and Stderr nil (/dev/null) so backgrounded clipboard owners
	// do not inherit pipes.
	cmd := sys.NewPgidCmd(cctx, sess.HomeDir, env, bin, argv[1:]...)
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Run(); err != nil {
		return formatCmdErr(argv[0], err, nil)
	}
	return nil
}
