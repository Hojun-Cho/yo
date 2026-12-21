package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type cmdSpec struct {
	name     string
	synopsis string
	summary  string
	usage    string
	run      func(context.Context, []string) error
}

// remoteSpec is the bare "yo <peer>" form.
var remoteSpec = cmdSpec{
	name: "yo",
	usage: `usage: yo [-C] [-T] [-s <name>] <peer> [cmd...]
  run shell or cmd on <peer> ('.' cwd, ':' $YO_CALLER, 'self')
  cmd is exec'd directly without a shell (use sh -c '...' for pipes/globs)
  -C         fail if working directory cannot be mapped on <peer>
  -T         disable remote PTY allocation
  -s <name>  persistent reattachable session (~. detach, auto reconnect)`,
}

var commands []cmdSpec

func init() {
	commands = []cmdSpec{
		{
			name:     "ps",
			synopsis: "ps [peer]",
			summary:  "list sessions (kill: yo ps <peer> kill <name|@id>)",
			usage: `usage: yo ps [peer] | yo ps <peer> kill <name|@id>
  list sessions across peers (unnamed sessions appear as @<id>), or kill one`,
			run: runPS,
		},
		{
			name:     "cp",
			synopsis: "cp <src> <dst>",
			summary:  "copy a file to or from a peer",
			usage: `usage: yo cp <src> <dst>
  copy a single regular file via <peer>:<path> or /n/<peer>/...
  '-' stdin/stdout, ':' $YO_CALLER`,
			run: runCP,
		},
		{
			name:     "fwd",
			synopsis: "fwd <peer> <spec...>",
			summary:  "forward ports or sockets",
			usage: `usage: yo fwd <peer> <spec...>
  port | lport:rport | [bind:]lport:host:rport   forward TCP port
  unix:/local.sock:<rport|unix:/p|npipe:...>     forward 0600 unix socket`,
			run: runFwd,
		},
		{
			name:     "open",
			synopsis: "open [-R] [peer] <target>",
			summary:  "open URL or path (-R reveal)",
			usage: `usage: yo open [-R] [peer] <target>
  open URL or path on <peer> (default self; ':' $YO_CALLER, '-' stdin)
  accepts local paths, /n/<peer>/..., <peer>:/<path>, or <peer>:C:\...; ':' $YO_CALLER
  remote files require /n mounted on the target host (macOS)
  -R  reveal in file manager`,
			run: runOpen,
		},
		{
			name:     "clip",
			synopsis: "clip [-w] [peer]",
			summary:  "read or write clipboard",
			usage: `usage: yo clip [-w] [peer]
  read or write (-w) UTF-8 text clipboard (default self; ':' $YO_CALLER)`,
			run: runClip,
		},
		{
			name:     "wake",
			synopsis: "wake <peer>",
			summary:  "send Wake-on-LAN packet",
			usage: `usage: yo wake <peer>
  send Wake-on-LAN packet locally and via peers`,
			run: runWake,
		},
		{
			name:     "peer",
			synopsis: "peer [add|rm] ...",
			summary:  "list, add, or remove peers",
			usage: `usage: yo peer | yo peer add <name> <ip[:port]> [mac[,mac...]|-] | yo peer rm <name>
  list, add, or remove peers (:0 outbound-only)`,
			run: func(ctx context.Context, args []string) error {
				return runPeer(ctx, sys.DefaultStateDir(), args, os.Stdout, func() error {
					return syncDaemonPeers(newLocalClient())
				})
			},
		},
		{
			name:     "daemon",
			synopsis: "daemon [-l addr]",
			summary:  "run daemon in foreground",
			usage: `usage: yo daemon [-l <addr>]
  run daemon in foreground (binds self in peers unless -l set)`,
			run: runDaemon,
		},
		{
			name:     "help",
			synopsis: "help [command]",
			summary:  "show usage",
			usage: `usage: yo help [command]
  show usage`,
			run: runHelp,
		},
	}
}

func lookupCmd(name string) (cmdSpec, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return cmdSpec{}, false
}

func isStdoutPipeClosed(err error) bool {
	pe, ok := errors.AsType[*os.PathError](err)
	return ok &&
		(pe.Path == os.Stdout.Name() || pe.Path == os.Stderr.Name()) &&
		sys.IsBrokenPipeErr(pe.Err)
}

func cliExitDecision(prefix, sub, usage string, err error) (code int, stdout, stderr string) {
	if errors.Is(err, flag.ErrHelp) {
		return 0, usage + "\n", ""
	}
	err = annotateCLIError(sub, err)
	if err == nil {
		return 0, "", ""
	}
	if ee, ok := errors.AsType[cliExitError](err); ok {
		if ee.Err == nil || isStdoutPipeClosed(ee.Err) {
			return ee.Code, "", ""
		}
		if errors.Is(ee.Err, context.Canceled) && (ee.Code == 1 || ee.Code == 130) {
			return 130, "", ""
		}
		if ue, ok := errors.AsType[usageTextError](ee.Err); ok {
			return ee.Code, "", string(ue) + "\n"
		}
		return ee.Code, "", prefix + ": " + ee.Err.Error() + "\n"
	}
	if isStdoutPipeClosed(err) {
		return 0, "", ""
	}
	if errors.Is(err, context.Canceled) {
		return 130, "", ""
	}
	if _, ok := errors.AsType[proto.InputError](err); ok {
		return 2, "", prefix + ": " + err.Error() + "\n"
	}
	return 1, "", prefix + ": " + err.Error() + "\n"
}

func exitCLI(prefix, sub, usage string, err error) {
	code, stdout, stderr := cliExitDecision(prefix, sub, usage, err)
	fmt.Fprint(os.Stdout, stdout)
	fmt.Fprint(os.Stderr, stderr)
	if code != 0 {
		os.Exit(code)
	}
}

func main() {
	ignoreSIGPIPE()
	if len(os.Args) < 2 {
		printUsage(os.Stdout)
		return
	}

	sub := os.Args[1]
	args := os.Args[2:]
	switch sub {
	case "-h", "-help", "--help":
		printUsage(os.Stdout)
		return
	}

	if spec, ok := lookupCmd(sub); ok {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		exitCLI("yo "+sub, sub, spec.usage, spec.run(ctx, args))
		return
	}

	exitCLI("yo", "", remoteSpec.usage, runRemote(context.Background(), os.Args[1:]))
}

func runHelp(_ context.Context, args []string) error {
	pos, err := parseFlags(newFlagSet("help"), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		printUsage(os.Stdout)
		return nil
	}
	if len(pos) > 1 {
		return badUsage("help")
	}
	c, ok := lookupCmd(pos[0])
	if !ok && pos[0] == remoteSpec.name {
		c, ok = remoteSpec, true
	}
	if !ok {
		return usageErrorf("unknown command %q", pos[0])
	}
	fmt.Fprintln(os.Stdout, c.usage)
	return nil
}

func daemonStartHint() string {
	if runtime.GOOS == "windows" {
		return "yo.exe daemon"
	}
	return "yo daemon"
}

func isLocalDaemonDialErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	_, ok := errors.AsType[*peer.LocalDialError](err)
	return ok
}

func annotateCLIError(sub string, err error) error {
	if err == nil || sub == "daemon" {
		return err
	}
	if ee, ok := errors.AsType[cliExitError](err); ok {
		if ee.Err == nil {
			return err
		}
		ann := annotateCLIError(sub, ee.Err)
		if ann == ee.Err {
			return err
		}
		return cliExitError{Code: ee.Code, Err: ann}
	}
	if isLocalDaemonDialErr(err) {
		return fmt.Errorf("%w (is yod running? start with: %s)", err, daemonStartHint())
	}
	return err
}

func printUsage(w io.Writer) {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "usage:\t")
	fmt.Fprintln(tw, "  yo [-C] [-T] [-s <name>] <peer> [cmd...]\topen remote shell or run command")
	fmt.Fprintln(tw, "\t")
	fmt.Fprintln(tw, "commands:\t")
	for _, c := range commands {
		fmt.Fprintf(tw, "  %s\t%s\n", c.synopsis, c.summary)
	}
	_ = tw.Flush()
	for ln := range strings.Lines(buf.String()) {
		fmt.Fprintln(w, strings.TrimRight(ln, " \n"))
	}
}

const defaultLocalAPITimeout = 30 * time.Second

func callLocalTarget(ctx context.Context, lc *peer.LocalClient, target string, op peer.Op, flags uint8, meta, body []byte) ([]byte, error) {
	if target != "" && (len(target) > peer.MaxMetaBytes || 2+len(target)+len(meta) > peer.MaxMetaBytes) {
		return nil, proto.BadInputf("target exceeds %d-byte metadata limit", peer.MaxMetaBytes)
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultLocalAPITimeout)
		defer cancel()
	}
	rep, err := lc.CallTarget(ctx, target, op, flags, meta, body)
	if err != nil {
		return nil, err
	}
	return rep.Body, nil
}

func newLocalClient() *peer.LocalClient {
	return peer.NewLocalClient(sys.DefaultSocketPath())
}

func callerTargetEnv() string {
	return strings.TrimSpace(os.Getenv("YO_CALLER"))
}
