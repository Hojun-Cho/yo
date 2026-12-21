package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Hojun-Cho/yo/internal/sys"
)

type cliExitError struct {
	Code int
	Err  error
}

type usageTextError string

func (e usageTextError) Error() string { return string(e) }

func (e cliExitError) Unwrap() error { return e.Err }

func (e cliExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func usageErr(err error) error {
	if _, ok := errors.AsType[cliExitError](err); ok {
		return err
	}
	return cliExitError{Code: 2, Err: err}
}

func usageErrorf(format string, a ...any) error {
	return cliExitError{Code: 2, Err: fmt.Errorf(format, a...)}
}

// newFlagSet returns a silent FlagSet for command name; parseFlags reports
// its errors.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags parses the flags preceding the positional arguments of command
// fs.Name() and returns the positionals. -h and --help yield flag.ErrHelp;
// other flag errors exit with status 2.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	pos, _, err := parseFlagsDash(fs, args)
	return pos, err
}

func parseFlagsDash(fs *flag.FlagSet, args []string) (pos []string, afterDash bool, err error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, false, err
		}
		return nil, false, usageErrorf("%v (%s)", err, usageLine(fs.Name()))
	}
	pos = fs.Args()
	return pos, sys.HasDashTerminator(fs, args[:len(args)-len(pos)]), nil
}

// badUsage reports the usage line of command name with exit status 2.
func badUsage(name string) error {
	return badUsageText(usageLine(name))
}

func badUsageText(msg string) error {
	return cliExitError{Code: 2, Err: usageTextError(msg)}
}

func usageLine(name string) string {
	c, ok := lookupCmd(name)
	if name == remoteSpec.name {
		c, ok = remoteSpec, true
	}
	if !ok {
		panic("yo: unknown command " + name)
	}
	first, _, _ := strings.Cut(c.usage, "\n")
	return first
}
