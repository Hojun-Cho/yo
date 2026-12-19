package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/Hojun-Cho/yo/internal/host"
	"github.com/Hojun-Cho/yo/internal/peer"
)

func parseWakeArgs(args []string) (string, error) {
	pos, err := parseFlags(newFlagSet("wake"), args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", badUsage("wake")
	}
	peerName := strings.TrimSpace(pos[0])
	if peerName == "" || strings.HasPrefix(peerName, "-") {
		return "", badUsage("wake")
	}
	return peerName, nil
}

func runWake(ctx context.Context, args []string) error {
	peerName, err := parseWakeArgs(args)
	if err != nil {
		return err
	}
	peerName, _, err = resolvePeerArg(peerName, newLazyCwd(), callerTargetEnv)
	if err != nil {
		return err
	}
	body, err := callLocalTarget(ctx, newLocalClient(), peerName, peer.OpWoL, 0, nil, nil)
	if err != nil {
		return err
	}
	res, err := host.DecodeWakeResult(body)
	if err != nil {
		return fmt.Errorf("invalid wake response: %w", err)
	}
	if len(res.Relays) == 0 {
		if len(res.Errors) > 0 {
			return fmt.Errorf("wake %s failed: %s", peerName, strings.Join(res.Errors, "; "))
		}
		return fmt.Errorf("no wake relays sent packets for %s", peerName)
	}
	if len(res.Errors) > 0 {
		fmt.Fprintf(os.Stderr, "yo wake: warning: %s\n", strings.Join(res.Errors, "; "))
	}
	fmt.Printf("sent WoL (%s) via %s\n", strings.Join(res.MACs, ", "), strings.Join(res.Relays, ", "))
	return nil
}
