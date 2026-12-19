package main

import (
	"context"
	"io"
	"os"
	"strings"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
)

func parseClipArgs(args []string) (peerName string, write bool, err error) {
	fs := newFlagSet("clip")
	fs.BoolVar(&write, "w", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return "", false, err
	}
	if len(pos) > 1 {
		return "", false, badUsage("clip")
	}
	if len(pos) == 1 {
		peerName = strings.TrimSpace(pos[0])
		if peerName == "" {
			return "", false, badUsage("clip")
		}
	}
	return peerName, write, nil
}

func runClipWithClient(ctx context.Context, lc *peer.LocalClient, peerName string, write bool, stdin io.Reader, stdout io.Writer) error {
	if write {
		data, err := io.ReadAll(io.LimitReader(stdin, proto.MaxSnarfBytes+1))
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return proto.BadInputf("empty clipboard input")
		}
		if len(data) > proto.MaxSnarfBytes {
			return proto.BadInputf("clipboard data exceeds %d bytes", proto.MaxSnarfBytes)
		}
		if err := proto.ValidateSnarf(data); err != nil {
			return err
		}
		_, err = callLocalTarget(ctx, lc, peerName, peer.OpSnarf, peer.FlagWrite, nil, data)
		return err
	}
	body, err := callLocalTarget(ctx, lc, peerName, peer.OpSnarf, 0, nil, nil)
	if err != nil {
		return err
	}
	if len(body) > 0 {
		_, err = stdout.Write(body)
	}
	return err
}

func runClip(ctx context.Context, args []string) error {
	peerName, write, err := parseClipArgs(args)
	if err != nil {
		return err
	}
	if peerName != "" {
		peerName, _, err = resolvePeerArg(peerName, newLazyCwd(), callerTargetEnv)
		if err != nil {
			return err
		}
	}
	return runClipWithClient(ctx, newLocalClient(), peerName, write, os.Stdin, os.Stdout)
}
