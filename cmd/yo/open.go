package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func formatRemoteMountPath(peerName, cleanSub string) string {
	if cleanSub == "/" {
		return "/n/" + peerName
	}
	if !strings.HasPrefix(cleanSub, "/") {
		return "/n/" + peerName + "/" + cleanSub
	}
	return "/n/" + peerName + cleanSub
}

func resolveClientOpenArg(raw, targetPeer string, resolveCwd func() string, homeDir, localHost string, resolveCaller func() string, goos string) (string, error) {
	if raw == "" {
		return "", proto.BadInputf("empty open target")
	}
	ops := osPaths(goos)
	if len(raw) >= len("file:") && strings.EqualFold(raw[:len("file:")], "file:") {
		if p, ok := wirepath.ParseFileURIPath(raw, localHost, ops.windows); ok {
			if drvPath, ok := wirepath.WinFileURIDrivePath(p); ok {
				p = drvPath
			}
			raw = p
		} else if targetPeer != "" && !strings.EqualFold(targetPeer, "self") {
			tp := strings.ToLower(targetPeer)
			if !wirepath.ValidPeerName(tp) {
				return "", proto.BadInputf("invalid peer name %q", targetPeer)
			}
			p, ok := wirepath.ParseFileURIPath(raw, tp, true)
			if !ok {
				return "", proto.BadInputf("invalid file URI %q", raw)
			}
			if drvPath, ok := wirepath.WinFileURIDrivePath(p); ok {
				p = drvPath
			}
			if _, _, kind := wirepath.SplitNetNPath(p); kind != wirepath.MountNone {
				if kind != wirepath.MountPeer {
					return "", proto.BadInputf("invalid open path %q", raw)
				}
				return wirepath.NormalizeNetNPath(p), nil
			}
			cleanSub, _, err := wirepath.CleanRemotePath(p)
			if err != nil {
				return "", proto.BadInputf("invalid open path %q", raw)
			}
			return formatRemoteMountPath(tp, cleanSub), nil
		} else {
			return "", proto.BadInputf("invalid file URI %q", raw)
		}
	}
	if _, _, kind := wirepath.SplitNetNPath(raw); kind != wirepath.MountNone {
		if kind != wirepath.MountPeer {
			return "", proto.BadInputf("invalid open path %q", raw)
		}
		return wirepath.NormalizeNetNPath(raw), nil
	}
	if _, hasScheme := proto.ParsePlumbURIScheme(raw); hasScheme {
		return raw, nil
	}

	switch {
	case ops.isAbs(raw):
		return localOpenPath(raw, ops.clean(raw))
	case ops.isHomeArg(raw):
		return resolveHomeOpenArg(raw, homeDir, ops)
	case ops.isForeignAbs(raw):
		if targetPeer != "" && !strings.EqualFold(targetPeer, "self") {
			p := strings.ToLower(targetPeer)
			if !wirepath.ValidPeerName(p) {
				return "", proto.BadInputf("invalid peer name %q", targetPeer)
			}
			cleanSub, _, err := wirepath.CleanRemotePath(raw)
			if err != nil {
				return "", proto.BadInputf("invalid open path %q", raw)
			}
			return formatRemoteMountPath(p, cleanSub), nil
		}
		return "", proto.BadInputf("remote path %q requires <peer>: prefix (e.g. <peer>:%s)", raw, raw)
	case ops.isDriveRelative(raw):
		return "", proto.BadInputf("invalid open path %q", raw)
	}
	if idx := strings.Index(raw, "://"); idx >= 0 && !strings.ContainsAny(raw[:idx], `/\`) {
		return "", proto.BadInputf("unsupported open target %q", raw)
	}
	if sub, ok := splitPeerOpenArg(raw, ops); ok {
		return resolvePeerOpenArg(raw, sub, homeDir, resolveCaller, resolveCwd, ops)
	}
	return resolveCwdOpenArg(raw, resolveCwd, ops)
}

// localOpenPath rejects local paths that alias the /n mount namespace.
func localOpenPath(raw, p string) (string, error) {
	if wirepath.IsNetNPath(p) {
		return "", proto.BadInputf("invalid open path %q", raw)
	}
	return p, nil
}

func resolveHomeOpenArg(raw, homeDir string, ops osPathOps) (string, error) {
	if homeDir == "" {
		return "", fmt.Errorf("resolve open target %q: home directory unavailable", raw)
	}
	rest := strings.TrimLeft(raw[1:], ops.homeSeps)
	if rest == "" {
		return localOpenPath(raw, ops.clean(homeDir))
	}
	return localOpenPath(raw, ops.join(homeDir, rest))
}

// splitPeerOpenArg reports whether raw has the form <peer>:/<path>, <peer>:~..., or <peer>:<drive>\...
func splitPeerOpenArg(raw string, ops osPathOps) (string, bool) {
	if ops.isLocalArg(raw) {
		return "", false
	}
	rawPeer, sub, ok := strings.Cut(raw, ":")
	isHome := sub == "~" || strings.HasPrefix(sub, "~/") || strings.HasPrefix(sub, `~\`)
	if !ok || (!strings.HasPrefix(sub, "/") && !isHome && !wirepath.IsWinDrivePath(sub)) {
		return "", false
	}
	name := strings.TrimSpace(rawPeer)
	if name == "" || name == "." || strings.EqualFold(name, "self") || wirepath.ValidPeerName(strings.ToLower(name)) {
		return sub, true
	}
	return "", false
}

func resolvePeerOpenArg(raw, sub, homeDir string, resolveCaller, resolveCwd func() string, ops osPathOps) (string, error) {
	p, _, err := parsePeerColonTarget(raw, resolveCaller, resolveCwd)
	if err != nil {
		return "", proto.BadInputf("%v", err)
	}
	p = strings.ToLower(p)
	if p != "self" {
		cleanSub, _, err := wirepath.CleanRemotePath(sub)
		if err != nil {
			return "", proto.BadInputf("invalid open path %q", raw)
		}
		return formatRemoteMountPath(p, cleanSub), nil
	}
	if _, _, kind := wirepath.SplitNetNPath(sub); kind != wirepath.MountNone {
		if kind != wirepath.MountPeer {
			return "", proto.BadInputf("invalid local open path %q", raw)
		}
		return wirepath.NormalizeNetNPath(sub), nil
	}
	if ops.isHomeArg(sub) {
		return resolveHomeOpenArg(sub, homeDir, ops)
	}
	if !ops.isAbs(sub) {
		return "", proto.BadInputf("invalid local open path %q", raw)
	}
	return localOpenPath(raw, ops.clean(sub))
}

func resolveCwdOpenArg(raw string, resolveCwd func() string, ops osPathOps) (string, error) {
	var cwd string
	if resolveCwd != nil {
		cwd = resolveCwd()
	}
	if cwd == "" {
		return "", fmt.Errorf("resolve open target %q: empty working directory", raw)
	}
	mPeer, mSub, kind := wirepath.JoinNetNPath(cwd, raw)
	if kind == wirepath.MountNone {
		return localOpenPath(raw, ops.join(cwd, raw))
	}
	if kind != wirepath.MountPeer {
		return "", proto.BadInputf("invalid open path %q", raw)
	}
	if mSub == "/" {
		return "/n/" + mPeer, nil
	}
	return "/n/" + mPeer + strings.TrimSuffix(mSub, "/"), nil
}

func readOpenStdin(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, proto.MaxPlumbBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > proto.MaxPlumbBytes {
		return "", proto.BadInputf("open target exceeds %d bytes", proto.MaxPlumbBytes)
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", proto.BadInputf("empty open target")
	}
	if strings.ContainsAny(s, "\r\n") {
		return "", proto.BadInputf("open expects a single target on stdin")
	}
	return s, nil
}

type openSpec struct {
	peer         string
	raw          string
	flag         uint8
	explicitPeer bool
}

func openTargetWithClient(ctx context.Context, lc *peer.LocalClient, spec openSpec, resolveCaller, resolveCwd func() string) error {
	homeDir := sys.UserHomeDir()
	localHost, _ := os.Hostname()
	targetPeer := ""
	if spec.explicitPeer && spec.peer != "" && !strings.EqualFold(spec.peer, "self") {
		targetPeer = spec.peer
	}
	target, err := resolveClientOpenArg(spec.raw, targetPeer, resolveCwd, homeDir, localHost, resolveCaller, runtime.GOOS)
	if err != nil {
		return err
	}

	_, err = callLocalTarget(ctx, lc, spec.peer, peer.OpOpen, spec.flag, nil, []byte(target))
	return err
}

func parseOpenArgs(args []string, stdin io.Reader, stdinIsTTY bool) (openSpec, error) {
	var spec openSpec
	var reveal bool
	fs := newFlagSet("open")
	fs.BoolVar(&reveal, "R", false, "")
	pos, afterDash, err := parseFlagsDash(fs, args)
	if err != nil {
		return openSpec{}, err
	}
	if reveal {
		spec.flag = peer.FlagReveal
	}
	switch len(pos) {
	case 0:
		if stdinIsTTY {
			return openSpec{}, badUsage("open")
		}
		if spec.raw, err = readOpenStdin(stdin); err != nil {
			return openSpec{}, err
		}
	case 1:
		if !afterDash && pos[0] == "-" {
			if spec.raw, err = readOpenStdin(stdin); err != nil {
				return openSpec{}, err
			}
		} else {
			spec.raw = pos[0]
		}
	case 2:
		spec.peer = strings.TrimSpace(pos[0])
		if spec.peer == "" {
			return openSpec{}, badUsage("open")
		}
		if !afterDash && pos[1] == "-" {
			if spec.raw, err = readOpenStdin(stdin); err != nil {
				return openSpec{}, err
			}
		} else {
			spec.raw = pos[1]
		}
		spec.explicitPeer = true
		return spec, nil
	default:
		return openSpec{}, badUsage("open")
	}
	return spec, nil
}

func runOpen(ctx context.Context, args []string) error {
	stdinIsTTY := sys.IsTerminal(int(os.Stdin.Fd()))
	spec, err := parseOpenArgs(args, os.Stdin, stdinIsTTY)
	if err != nil {
		return err
	}
	resolveCwd := newLazyCwd()
	if spec.peer != "" {
		spec.peer, _, err = resolvePeerArg(spec.peer, resolveCwd, callerTargetEnv)
		if err != nil {
			return err
		}
	}
	return openTargetWithClient(ctx, newLocalClient(), spec, callerTargetEnv, resolveCwd)
}
