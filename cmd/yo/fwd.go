package main

import (
	"context"
	"os"
	"strings"

	"github.com/Hojun-Cho/yo/internal/fwd"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type fwdRequestSpec struct {
	peer  string
	specs []string
}

func parseFwdArgs(args []string) (fwdRequestSpec, error) {
	pos, err := parseFlags(newFlagSet("fwd"), args)
	if err != nil {
		return fwdRequestSpec{}, err
	}
	if len(pos) < 2 {
		return fwdRequestSpec{}, badUsage("fwd")
	}
	peerName := strings.TrimSpace(pos[0])
	if peerName == "" {
		return fwdRequestSpec{}, badUsage("fwd")
	}
	return fwdRequestSpec{peer: peerName, specs: pos[1:]}, nil
}

func runFwd(ctx context.Context, args []string) error {
	spec, err := parseFwdArgs(args)
	if err != nil {
		return err
	}
	spec.peer, _, err = resolvePeerArg(spec.peer, newLazyCwd(), callerTargetEnv)
	if err != nil {
		return err
	}
	return fwd.RunClients(ctx, sys.DefaultSocketPath(), spec.peer, spec.specs, os.Stderr)
}
