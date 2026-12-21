//go:build darwin || linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Hojun-Cho/yo/internal/plumb"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	maxInputBytes = 64 << 10
	usageText     = `usage: plumb [-n] [-f rules] [-w dir] [target]
  route a target through ordered plumbing rules
  -n         print matched rule and argv without running
  -f rules   rules file override (default ~/.config/plumb/rules)
  -w dir     working directory override

flags must precede target (use -- before target starting with -); reads stdin when no target or '-' is given.`
)

type usageError string

func (e usageError) Error() string { return string(e) }

type execPlan struct {
	res       plumb.Result
	wdir      string
	chdir     string
	fromStdin bool
}

func main() {
	if code := run(os.Args[1:]); code != 0 {
		os.Exit(code)
	}
}

func run(args []string) int {
	err := runErr(args)
	if err == nil {
		return 0
	}
	if ue, ok := errors.AsType[usageError](err); ok {
		fmt.Fprintf(os.Stderr, "plumb: %s\n", string(ue))
		return 2
	}
	fmt.Fprintf(os.Stderr, "plumb: %v\n", err)
	return 1
}

func runErr(args []string) error {
	plan, err := prepare(args, os.Stdin, sys.IsTerminal(int(os.Stdin.Fd())), os.Stdout)
	if err != nil || plan == nil {
		return err
	}
	if plan.chdir != "" {
		if err := os.Chdir(plan.chdir); err != nil {
			return fmt.Errorf("chdir %s: %w", plan.chdir, err)
		}
	}
	_ = os.Setenv("PWD", plan.wdir)

	bin, err := exec.LookPath(plan.res.Argv[0])
	if err != nil {
		return fmt.Errorf("line %d: %w", plan.res.Line, err)
	}
	if plan.fromStdin && sys.IsTerminal(int(os.Stdout.Fd())) {
		if fd, err := syscall.Open("/dev/tty", syscall.O_RDWR|syscall.O_CLOEXEC, 0); err == nil {
			_ = dupStdin(fd)
			_ = syscall.Close(fd)
		}
	}
	if err := syscall.Exec(bin, plan.res.Argv, os.Environ()); err != nil {
		return fmt.Errorf("line %d: exec %s: %w", plan.res.Line, bin, err)
	}
	return nil
}

func prepare(args []string, stdin io.Reader, stdinTTY bool, stdout io.Writer) (*execPlan, error) {
	fs := flag.NewFlagSet("plumb", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("n", false, "")
	rulesFile := fs.String("f", "", "")
	wdirFlag := fs.String("w", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err := io.WriteString(stdout, usageText+"\n")
			return nil, err
		}
		return nil, usageError(err.Error())
	}

	var fSet, wSet bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "f":
			fSet = true
		case "w":
			wSet = true
		}
	})
	if fSet && *rulesFile == "" {
		return nil, usageError("-f requires a non-empty path")
	}
	if wSet && *wdirFlag == "" {
		return nil, usageError("-w requires a non-empty path")
	}

	pos := fs.Args()
	afterDash := sys.HasDashTerminator(fs, args[:len(args)-len(pos)])
	var (
		target    string
		fromStdin bool
	)
	switch len(pos) {
	case 0:
		fromStdin = true
		if stdinTTY {
			return nil, usageError("missing target (see -h for usage)")
		}
	case 1:
		if !afterDash && pos[0] == "-" {
			fromStdin = true
		} else {
			target = pos[0]
		}
	default:
		return nil, usageError("expected at most one target")
	}

	if fromStdin {
		raw, err := io.ReadAll(io.LimitReader(stdin, maxInputBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(raw) > maxInputBytes {
			return nil, usageError(fmt.Sprintf("target exceeds %d KiB limit", maxInputBytes>>10))
		}
		target = strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	}
	if err := validateTarget(target); err != nil {
		return nil, err
	}

	home := sys.UserHomeDir()
	var rPath string
	if fSet {
		rPath = sys.ExpandHome(*rulesFile)
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" && filepath.IsAbs(xdg) {
			rPath = filepath.Join(xdg, "plumb", "rules")
		} else {
			if home == "" {
				return nil, errors.New("cannot determine rules path (set -f)")
			}
			rPath = filepath.Join(home, ".config", "plumb", "rules")
		}
	}
	f, err := os.Open(rPath)
	if err != nil {
		return nil, fmt.Errorf("read rules: %w", err)
	}
	rules, err := plumb.ParseRules(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("parse rules %s: %w", rPath, err)
	}

	var wdir, chdir string
	if wSet {
		wdir, err = filepath.Abs(sys.ExpandHome(*wdirFlag))
		if err != nil {
			return nil, fmt.Errorf("wdir %s: %w", *wdirFlag, err)
		}
		fi, err := os.Stat(wdir)
		if err != nil {
			return nil, fmt.Errorf("wdir %s: %w", wdir, err)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("wdir %s: not a directory", wdir)
		}
	} else {
		wdir, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("getwd: %w", err)
		}
		wdir = filepath.Clean(wdir)
	}

	wdir = wirepath.StripDarwinNFirmlink(wirepath.ResolveMountedCwd(wdir))
	if wSet {
		chdir = wdir
	}
	host, _ := os.Hostname()

	res, ok := plumb.Match(rules, target, wdir, home, host)
	if !ok {
		return nil, fmt.Errorf("no match: %.60q", target)
	}
	if *dryRun {
		var b strings.Builder
		fmt.Fprintf(&b, "line %d:", res.Line)
		for _, arg := range res.Argv {
			fmt.Fprintf(&b, " %q", arg)
		}
		b.WriteByte('\n')
		_, err := io.WriteString(stdout, b.String())
		return nil, err
	}

	return &execPlan{res: res, wdir: wdir, chdir: chdir, fromStdin: fromStdin}, nil
}

func validateTarget(s string) error {
	if strings.TrimSpace(s) == "" {
		return usageError("empty target")
	}
	if strings.IndexByte(s, 0) >= 0 {
		return usageError("target cannot contain NUL byte")
	}
	return nil
}
