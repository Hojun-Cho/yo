package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
)

type cpDirection uint8

const (
	cpPush cpDirection = iota + 1
	cpPushStdin
	cpPull
	cpPullStdout
	cpPeerToPeer
)

type cpRemoteSrc struct {
	peer string
	path string
}

type cpSpec struct {
	dir        cpDirection
	recursive  bool
	update     bool
	intoDir    bool
	localPaths []string
	remoteSrcs []cpRemoteSrc
	dstPeer    string
	dstPath    string
	dstLocal   string
}

func requireMultiSrcDir(n int, intoDir bool, dstArg string) error {
	if n > 1 && !intoDir {
		return usageErrorf("%q: not a directory (end in ':' or '/')", dstArg)
	}
	return nil
}

func parseCPArgs(args []string, resolveCaller, resolveCwd func() string) (cpSpec, error) {
	return parseCPArgsForOS(args, resolveCaller, resolveCwd, runtime.GOOS)
}

func parseCPArgsForOS(args []string, resolveCaller, resolveCwd func() string, goos string) (cpSpec, error) {
	fs := newFlagSet("cp")
	var recursive, update bool
	fs.BoolVar(&recursive, "r", false, "")
	fs.BoolVar(&update, "u", false, "")
	pos, afterDash, err := parseFlagsDash(fs, args)
	if err != nil {
		return cpSpec{}, err
	}
	if len(pos) < 2 {
		return cpSpec{}, badUsage("cp")
	}
	dstArg := pos[len(pos)-1]
	srcArgs := pos[:len(pos)-1]
	if dstArg == "" {
		return cpSpec{}, badUsage("cp")
	}

	dst, err := parseEndpoint(dstArg, afterDash, resolveCaller, resolveCwd, goos)
	if err != nil {
		return cpSpec{}, usageErr(err)
	}
	srcs := make([]parsedEndpoint, len(srcArgs))
	anyRemote, anyLocal := false, false
	for i, arg := range srcArgs {
		if arg == "" {
			return cpSpec{}, badUsage("cp")
		}
		if !afterDash && len(srcArgs) > 1 && arg == "-" {
			return cpSpec{}, usageErrorf("stdin '-': single source only")
		}
		ep, err := parseEndpoint(arg, afterDash, resolveCaller, resolveCwd, goos)
		if err != nil {
			return cpSpec{}, usageErr(err)
		}
		srcs[i] = ep
		if ep.kind == targetRemote {
			anyRemote = true
		} else {
			anyLocal = true
		}
	}
	if anyRemote && anyLocal {
		return cpSpec{}, usageErrorf("cannot mix local and remote sources")
	}
	if !anyRemote && dst.kind != targetRemote {
		return cpSpec{}, usageErrorf("at least one remote path (<peer>:<path> or /n/<peer>/...) is required")
	}

	if !anyRemote {
		clean, intoDir, err := cleanRemotePath(dst.rawSub)
		if err != nil {
			return cpSpec{}, usageErr(err)
		}
		dir := cpPush
		if !afterDash && len(srcs) == 1 && srcs[0].local == "-" {
			if recursive {
				return cpSpec{}, usageErrorf("stdin '-': cannot use -r")
			}
			if update {
				return cpSpec{}, usageErrorf("stdin '-': cannot use -u")
			}
			if intoDir {
				return cpSpec{}, usageErrorf("stdin '-': dst must be a file")
			}
			dir = cpPushStdin
		}
		if err := requireMultiSrcDir(len(srcs), intoDir, dstArg); err != nil {
			return cpSpec{}, err
		}
		localPaths := make([]string, len(srcs))
		for i, s := range srcs {
			localPaths[i] = s.local
		}
		return cpSpec{
			dir:        dir,
			recursive:  recursive,
			update:     update,
			intoDir:    intoDir,
			localPaths: localPaths,
			dstPeer:    dst.peer,
			dstPath:    clean,
		}, nil
	}

	remoteSrcs := make([]cpRemoteSrc, len(srcs))
	for i, s := range srcs {
		clean, hasDirSuffix, err := cleanRemotePath(s.rawSub)
		if err != nil {
			return cpSpec{}, usageErr(err)
		}
		if !recursive && hasDirSuffix {
			return cpSpec{}, usageErrorf("omitting remote directory %q (use -r)", srcArgs[i])
		}
		remoteSrcs[i] = cpRemoteSrc{peer: s.peer, path: clean}
	}
	if dst.kind == targetRemote {
		dClean, dIntoDir, err := cleanRemotePath(dst.rawSub)
		if err != nil {
			return cpSpec{}, usageErr(err)
		}
		if err := requireMultiSrcDir(len(remoteSrcs), dIntoDir, dstArg); err != nil {
			return cpSpec{}, err
		}
		return cpSpec{
			dir:        cpPeerToPeer,
			recursive:  recursive,
			update:     update,
			intoDir:    dIntoDir,
			remoteSrcs: remoteSrcs,
			dstPeer:    dst.peer,
			dstPath:    dClean,
		}, nil
	}
	dir := cpPull
	if !afterDash && dst.local == "-" {
		if len(remoteSrcs) > 1 {
			return cpSpec{}, usageErrorf("stdout '-': single source only")
		}
		if recursive {
			return cpSpec{}, usageErrorf("stdout '-': cannot use -r")
		}
		if update {
			return cpSpec{}, usageErrorf("stdout '-': cannot use -u")
		}
		dir = cpPullStdout
	}
	return cpSpec{
		dir:        dir,
		recursive:  recursive,
		update:     update,
		remoteSrcs: remoteSrcs,
		dstLocal:   dst.local,
	}, nil
}

func runCP(ctx context.Context, args []string) error {
	spec, err := parseCPArgs(args, callerTargetEnv, newLazyCwd())
	if err != nil {
		return err
	}
	return runCPWithClient(ctx, newLocalClient(), spec, os.Stdin, os.Stdout, os.Stderr)
}

func runCPWithClient(ctx context.Context, lc *peer.LocalClient, spec cpSpec, stdin io.Reader, stdout, stderr io.Writer) error {
	opts := fs.CopyOptions{
		Recursive: spec.recursive,
		Update:    spec.update,
		IntoDir:   spec.intoDir,
		OnWarn: func(msg string) {
			fmt.Fprintln(stderr, msg)
		},
	}

	switch spec.dir {
	case cpPeerToPeer:
		for _, src := range spec.remoteSrcs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fs.Send(ctx, lc, src.peer, src.path, spec.dstPeer, spec.dstPath, opts); err != nil {
				return err
			}
		}
		return nil
	case cpPushStdin:
		return fs.PushReader(ctx, lc, stdin, spec.dstPeer, spec.dstPath, opts)
	case cpPush:
		return fs.Push(ctx, lc, spec.localPaths, spec.dstPeer, spec.dstPath, opts)
	case cpPullStdout:
		return fs.PullWriter(ctx, lc, spec.remoteSrcs[0].peer, spec.remoteSrcs[0].path, stdout)
	case cpPull:
		return runCPPull(ctx, lc, spec, opts)
	default:
		panic(fmt.Sprintf("yo cp: unknown direction %d", spec.dir))
	}
}

func runCPPull(ctx context.Context, lc *peer.LocalClient, spec cpSpec, opts fs.CopyOptions) error {
	srcs := spec.remoteSrcs
	if len(srcs) > 1 {
		fi, err := os.Stat(spec.dstLocal)
		switch {
		case err == nil && !fi.IsDir():
			return fmt.Errorf("%q: not a directory", spec.dstLocal)
		case errors.Is(err, os.ErrNotExist) && (strings.HasSuffix(spec.dstLocal, "/") || strings.HasSuffix(spec.dstLocal, string(filepath.Separator))):
			if merr := os.MkdirAll(spec.dstLocal, 0o755); merr != nil {
				return merr
			}
		case errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("%q: not an existing directory", spec.dstLocal)
		case err != nil:
			return err
		}
		opts.IntoDir = true
	}
	for _, src := range srcs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fs.Pull(ctx, lc, src.peer, src.path, spec.dstLocal, opts); err != nil {
			return err
		}
	}
	return nil
}
