//go:build darwin && !ios

package host

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func platformSnarfRead(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u, ok := resolveDarwinAquaUser()
	if !ok {
		return nil, errors.New("no graphical session active")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := sys.NewPgidCmd(cctx, "", darwinAquaEnv(u), "/usr/bin/pbpaste")
	stdout, stderr, err := runCmdBounded(cmd, proto.MaxSnarfBytes+1, maxCmdStderrBytes)
	if err != nil {
		return nil, formatCmdErr("pbpaste", err, stderr)
	}
	return stdout, nil
}

func platformSnarfWrite(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u, ok := resolveDarwinAquaUser()
	if !ok {
		return errors.New("no graphical session active")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := sys.NewPgidCmd(cctx, "", darwinAquaEnv(u), "/usr/bin/pbcopy")
	cmd.Stdin = bytes.NewReader(data)
	_, stderr, err := runCmdBounded(cmd, 0, maxCmdStderrBytes)
	if err != nil {
		return formatCmdErr("pbcopy", err, stderr)
	}
	return nil
}
