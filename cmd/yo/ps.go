package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Hojun-Cho/yo/internal/cpu"
	"github.com/Hojun-Cho/yo/internal/proto"
)

type psRequestSpec struct {
	Peer string
	Kill string
}

func parsePSArgs(args []string) (psRequestSpec, error) {
	pos, err := parseFlags(newFlagSet("ps"), args)
	if err != nil {
		return psRequestSpec{}, err
	}
	if len(pos) == 0 {
		return psRequestSpec{}, nil
	}
	peerName := strings.TrimSpace(pos[0])
	if peerName == "" || strings.HasPrefix(peerName, "-") {
		return psRequestSpec{}, badUsage("ps")
	}
	if len(pos) == 1 {
		return psRequestSpec{Peer: peerName}, nil
	}
	if pos[1] != "kill" || len(pos) != 3 {
		return psRequestSpec{}, badUsage("ps")
	}
	name := strings.TrimSpace(pos[2])
	if !proto.ValidSessionTarget(name) {
		return psRequestSpec{}, usageErrorf("invalid session name %q", pos[2])
	}
	return psRequestSpec{Peer: peerName, Kill: name}, nil
}

func formatPSRow(peerName, row string) string {
	cols := strings.Split(row, "\t")
	if len(cols) >= 5 {
		if sec, err := strconv.ParseUint(cols[4], 10, 64); err == nil {
			cols[4] = formatCompactUptime(sec)
		}
	}
	return peerName + "\t" + strings.Join(cols, "\t")
}

func runPS(ctx context.Context, args []string) error {
	spec, err := parsePSArgs(args)
	if err != nil {
		return err
	}
	if spec.Peer != "" {
		spec.Peer, _, err = resolvePeerArg(spec.Peer, newLazyCwd(), callerTargetEnv)
		if err != nil {
			return err
		}
	}
	lc := newLocalClient()
	if spec.Kill != "" {
		return cpu.KillSession(ctx, lc, spec.Peer, spec.Kill)
	}
	const psHeader = "PEER\tSESSION\tSTATE\tPTY\tATTACHED\tAGE\tCMD"
	res, err := cpu.ListSessions(ctx, lc, spec.Peer)
	if err != nil {
		return err
	}
	out := []string{psHeader}
	var okCount int
	var hadErr bool
	for _, r := range res {
		if r.Err != nil {
			hadErr = true
			fmt.Fprintf(os.Stderr, "yo ps: %s: %s\n", r.Peer, r.Err)
			continue
		}
		okCount++
		for _, row := range r.Lines {
			out = append(out, formatPSRow(r.Peer, row))
		}
	}
	if okCount == 0 && hadErr {
		return cliExitError{Code: 1}
	}
	if len(out) <= 1 {
		return nil
	}
	return writeTSVTable(os.Stdout, out)
}

func writeTSVTable(w io.Writer, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, line := range lines {
		fmt.Fprintln(tw, line)
	}
	return tw.Flush()
}

func formatCompactUptime(sec uint64) string {
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%dm", sec/60)
	}
	if sec < 86400 {
		return fmt.Sprintf("%dh%dm", sec/3600, (sec%3600)/60)
	}
	return fmt.Sprintf("%dd%dh", sec/86400, (sec%86400)/3600)
}
