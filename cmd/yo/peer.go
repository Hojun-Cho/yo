package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

func syncDaemonPeers(lc *peer.LocalClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := lc.Call(ctx, peer.OpPeerSync, 0, nil, nil)
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*peer.LocalDialError](err); ok && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
		return nil
	}
	return fmt.Errorf("daemon reload: %w", err)
}

func runPeer(_ context.Context, stateDir string, args []string, stdout io.Writer, syncDaemon func() error) error {
	pos, err := parseFlags(newFlagSet("peer"), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		entries, err := peer.LoadPeersFile(stateDir)
		if err != nil {
			return err
		}
		slices.SortFunc(entries, func(a, b peer.Peer) int {
			return cmp.Compare(a.Name, b.Name)
		})
		if len(entries) == 0 {
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		for _, e := range entries {
			if len(e.MACs) > 0 {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", e.Name, e.Addr, strings.Join(e.MACs, ","))
			} else {
				fmt.Fprintf(tw, "%s\t%s\n", e.Name, e.Addr)
			}
		}
		return tw.Flush()
	}

	switch pos[0] {
	case "add":
		if len(pos) != 3 && len(pos) != 4 {
			return badUsageText("usage: yo peer add <name> <ip[:port]> [mac[,mac...]|-]")
		}
		var rawMACs string
		if len(pos) == 4 {
			if strings.TrimSpace(pos[3]) == "" {
				return badUsageText("usage: yo peer add <name> <ip[:port]> [mac[,mac...]|-]")
			}
			rawMACs = pos[3]
		}
		if err := peer.AddPeer(stateDir, pos[1], pos[2], rawMACs); err != nil {
			if errors.Is(err, peer.ErrInvalidPeer) {
				return usageErr(err)
			}
			return err
		}
		if syncDaemon != nil {
			return syncDaemon()
		}
		return nil

	case "rm":
		if len(pos) != 2 {
			return badUsageText("usage: yo peer rm <name>")
		}
		if err := peer.RemovePeer(stateDir, pos[1]); err != nil {
			if errors.Is(err, peer.ErrInvalidPeer) {
				return usageErr(err)
			}
			return err
		}
		if syncDaemon != nil {
			return syncDaemon()
		}
		return nil

	default:
		return usageErrorf("unknown subcommand %q (expected add or rm)", pos[0])
	}
}
