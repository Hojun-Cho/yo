package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Hojun-Cho/yo/internal/cpu"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func parseRemoteArgs(args []string) (cpu.ClientOptions, error) {
	fs := newFlagSet(remoteSpec.name)
	requireCwd := fs.Bool("C", false, "")
	session := fs.String("s", "", "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return cpu.ClientOptions{}, err
	}
	opts := cpu.ClientOptions{
		Session:    strings.TrimSpace(*session),
		RequireCwd: *requireCwd,
	}
	var sessionSet bool
	fs.Visit(func(f *flag.Flag) { sessionSet = sessionSet || f.Name == "s" })
	if sessionSet && !proto.ValidSessionName(opts.Session) {
		return cpu.ClientOptions{}, usageErrorf("invalid session name %q", *session)
	}
	if len(pos) == 0 {
		return cpu.ClientOptions{}, badUsage(remoteSpec.name)
	}
	opts.Peer = strings.TrimSpace(pos[0])
	if opts.Peer == "" {
		return cpu.ClientOptions{}, badUsage(remoteSpec.name)
	}
	if len(pos) > 1 {
		opts.Cmd = pos[1:]
	}
	return opts, nil
}

func runRemote(_ context.Context, args []string) error {
	opts, err := parseRemoteArgs(args)
	if err != nil {
		return err
	}
	opts.Peer, opts.LocalCwd, err = resolvePeerArg(opts.Peer, newLazyCwd(), callerTargetEnv)
	if err != nil {
		return err
	}
	opts.Caller = callerTargetEnv()
	opts.Self = peer.LoadSelfName(sys.DefaultStateDir())
	opts.SocketPath = sys.DefaultSocketPath()

	res, err := cpu.RunClient(context.Background(), opts)
	if err != nil {
		if res.ExitCode == 0 {
			return err
		}
		return cliExitError{Code: res.ExitCode, Err: err}
	}
	if res.Detached {
		fmt.Fprintf(os.Stderr, "detached: yo -s %s %s\n", opts.Session, res.Peer)
	}
	if res.ExitCode != 0 {
		return cliExitError{Code: res.ExitCode}
	}
	return nil
}
