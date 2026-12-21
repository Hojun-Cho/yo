package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

type cpDirection uint8

const (
	cpPush cpDirection = iota + 1
	cpPushStdin
	cpPull
	cpPullStdout
)

type cpSpec struct {
	dir      cpDirection
	intoDir  bool
	localSrc string
	srcPeer  string
	srcPath  string
	dstPeer  string
	dstPath  string
	dstLocal string
}

func parseCPArgs(args []string, resolveCaller, resolveCwd func() string) (cpSpec, error) {
	return parseCPArgsForOS(args, resolveCaller, resolveCwd, runtime.GOOS)
}

func parseCPArgsForOS(args []string, resolveCaller, resolveCwd func() string, goos string) (cpSpec, error) {
	fset := newFlagSet("cp")
	pos, afterDash, err := parseFlagsDash(fset, args)
	if err != nil {
		return cpSpec{}, err
	}
	if len(pos) != 2 || pos[0] == "" || pos[1] == "" {
		return cpSpec{}, badUsage("cp")
	}

	src, err := parseEndpoint(pos[0], afterDash, resolveCaller, resolveCwd, goos)
	if err != nil {
		return cpSpec{}, usageErr(err)
	}
	dst, err := parseEndpoint(pos[1], afterDash, resolveCaller, resolveCwd, goos)
	if err != nil {
		return cpSpec{}, usageErr(err)
	}

	switch {
	case src.kind != targetRemote && dst.kind != targetRemote:
		return cpSpec{}, usageErrorf("at least one remote path (<peer>:<path> or /n/<peer>/...) is required")
	case src.kind == targetRemote && dst.kind == targetRemote:
		return cpSpec{}, usageErrorf("peer-to-peer copy is not supported; use system cp via /n/<peer>")
	}

	if src.kind != targetRemote {
		clean, intoDir, err := wirepath.CleanRemotePath(dst.rawSub)
		if err != nil {
			return cpSpec{}, usageErr(err)
		}
		if !afterDash && src.local == "-" {
			if intoDir {
				return cpSpec{}, usageErrorf("stdin '-': dst must be a file")
			}
			return cpSpec{
				dir:     cpPushStdin,
				dstPeer: dst.peer,
				dstPath: clean,
			}, nil
		}
		return cpSpec{
			dir:      cpPush,
			intoDir:  intoDir,
			localSrc: src.local,
			dstPeer:  dst.peer,
			dstPath:  clean,
		}, nil
	}

	clean, hasDirSuffix, err := wirepath.CleanRemotePath(src.rawSub)
	if err != nil {
		return cpSpec{}, usageErr(err)
	}
	if hasDirSuffix {
		return cpSpec{}, usageErrorf("cannot copy directory %q", pos[0])
	}
	if !afterDash && dst.local == "-" {
		return cpSpec{
			dir:     cpPullStdout,
			srcPeer: src.peer,
			srcPath: clean,
		}, nil
	}
	return cpSpec{
		dir:      cpPull,
		srcPeer:  src.peer,
		srcPath:  clean,
		dstLocal: dst.local,
	}, nil
}

func runCP(ctx context.Context, args []string) error {
	spec, err := parseCPArgs(args, callerTargetEnv, newLazyCwd())
	if err != nil {
		return err
	}
	return runCPWithClient(ctx, newLocalClient(), spec, os.Stdin, os.Stdout)
}

func runCPWithClient(ctx context.Context, lc *peer.LocalClient, spec cpSpec, stdin io.Reader, stdout io.Writer) error {
	switch spec.dir {
	case cpPushStdin:
		return fs.PushReader(ctx, lc, stdin, spec.dstPeer, spec.dstPath)
	case cpPush:
		return fs.Push(ctx, lc, spec.localSrc, spec.dstPeer, spec.dstPath, spec.intoDir)
	case cpPullStdout:
		return fs.PullWriter(ctx, lc, spec.srcPeer, spec.srcPath, stdout)
	case cpPull:
		return fs.Pull(ctx, lc, spec.srcPeer, spec.srcPath, spec.dstLocal)
	default:
		panic(fmt.Sprintf("yo cp: unknown direction %d", spec.dir))
	}
}
