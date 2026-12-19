package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/to"
)

const (
	maxInputBytes = 4 << 20
	usageText     = `usage: to [-e | -p] [-t ko|en] [-m model] [text...]
  translate text or stdin between Korean and English
  -e         explain in developer terms
  -p         proofread without translating
  -t ko|en   language (default: auto)
  -m model   model override

flags must precede text (use -- before text starting with -); reads stdin when no text (or -) is given.
config: ~/.config/to/config (TO_CONFIG)`
)

type usageError string

func (e usageError) Error() string { return string(e) }

type cliOpts struct {
	help      bool
	mode      to.Mode
	target    to.Lang
	model     string
	text      string
	readStdin bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, sys.IsTerminal(int(os.Stdin.Fd())), os.Stdout, sys.IsTerminal(int(os.Stdout.Fd())), os.Stderr)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func parseArgs(args []string, stdinCharDev bool) (cliOpts, error) {
	fs := flag.NewFlagSet("to", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	explain := fs.Bool("e", false, "")
	proofread := fs.Bool("p", false, "")
	langFlag := fs.String("t", "", "")
	modelFlag := fs.String("m", "", "")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cliOpts{help: true}, nil
		}
		return cliOpts{}, usageError(err.Error())
	}

	var o cliOpts
	if *explain && *proofread {
		return o, usageError("-e and -p cannot be combined")
	}
	switch {
	case *explain:
		o.mode = to.ModeExplain
	case *proofread:
		o.mode = to.ModeProofread
	}

	var setLang, setModel bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "t":
			setLang = true
		case "m":
			setModel = true
		}
	})
	if setLang {
		l, err := to.ParseLang(*langFlag)
		if err != nil {
			return o, usageError(err.Error())
		}
		o.target = l
	}
	if setModel {
		m := strings.Trim(*modelFlag, " \t")
		if m == "" || !to.ValidToken(m) {
			return o, usageError("-m requires a valid model name")
		}
		o.model = m
	}

	pos := fs.Args()
	afterDash := sys.HasDashTerminator(fs, args[:len(args)-len(pos)])
	switch {
	case len(pos) == 0:
		if stdinCharDev {
			return o, usageError("missing text or piped stdin (see -h for usage)")
		}
		o.readStdin = true
	case !afterDash && len(pos) == 1 && pos[0] == "-":
		o.readStdin = true
	default:
		o.text = strings.Join(pos, " ")
	}
	return o, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdinCharDev bool, stdout io.Writer, stdoutCharDev bool, stderr io.Writer) int {
	err := runErr(ctx, args, stdin, stdinCharDev, stdout, stdoutCharDev)
	if err == nil {
		return 0
	}
	if ue, ok := errors.AsType[usageError](err); ok {
		_, _ = io.WriteString(stderr, "to: "+string(ue)+"\n")
		return 2
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	_, _ = io.WriteString(stderr, "to: "+err.Error()+"\n")
	return 1
}

func runErr(ctx context.Context, args []string, stdin io.Reader, stdinCharDev bool, stdout io.Writer, stdoutCharDev bool) error {
	opts, err := parseArgs(args, stdinCharDev)
	if err != nil {
		return err
	}
	if opts.help {
		_, err := io.WriteString(stdout, usageText+"\n")
		return err
	}

	cfg, cfgPath, err := to.LoadConfig()
	if err != nil {
		return err
	}
	if opts.model != "" {
		cfg.Model = opts.model
	}
	if cfg.URL == "" {
		return fmt.Errorf("missing url in %s", cfgPath)
	}
	if cfg.Model == "" {
		return fmt.Errorf("missing model in %s", cfgPath)
	}

	client, err := to.NewClient(cfg)
	if err != nil {
		return err
	}

	var (
		rawText       string
		ensureNewline bool
	)
	if opts.readStdin {
		rawStdin, err := io.ReadAll(io.LimitReader(stdin, maxInputBytes+1))
		if err != nil {
			return fmt.Errorf("read stdin: %w", err)
		}
		rawText = string(rawStdin)
		ensureNewline = stdoutCharDev
	} else {
		rawText = opts.text
		ensureNewline = true
	}

	if len(rawText) > maxInputBytes {
		return usageError(fmt.Sprintf("input exceeds %d MiB limit", maxInputBytes>>20))
	}
	if !to.ValidText(rawText) {
		return usageError("input must be valid UTF-8 text")
	}

	cleaned, wrap := to.Clean(rawText)
	if strings.TrimSpace(cleaned) == "" {
		return usageError("empty input")
	}

	ws := to.NewWrapStream(stdout, wrap.ForMode(opts.mode, ensureNewline))
	req := to.Request{
		Mode:   opts.mode,
		Target: opts.target,
		Text:   cleaned,
	}
	if err := client.Stream(ctx, req, ws); err != nil {
		if ws.Wrote() {
			_, _ = io.WriteString(stdout, "\n")
		}
		return err
	}
	return ws.Flush()
}
