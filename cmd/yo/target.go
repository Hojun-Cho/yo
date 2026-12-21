package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

type osPathOps struct {
	windows      bool
	homeSeps     string
	isAbs        func(string) bool
	isForeignAbs func(string) bool
	isLocalArg   func(string) bool
	clean        func(string) string
	join         func(cwd, rel string) string
}

func cleanWinPath(p string) string {
	if strings.HasPrefix(p, `\\`) {
		norm := strings.ReplaceAll(p[2:], `\`, "/")
		server, afterSrv, hasShare := strings.Cut(norm, "/")
		if hasShare && server != "" {
			share, rest, _ := strings.Cut(afterSrv, "/")
			if share != "" {
				cleanRest := path.Clean("/" + rest)
				if cleanRest == "/" {
					return `\\` + server + `\` + share
				}
				return `\\` + server + `\` + share + strings.ReplaceAll(cleanRest, "/", `\`)
			}
		}
		return `\` + strings.ReplaceAll(path.Clean("/"+norm), "/", `\`)
	}
	return wirepath.CleanTargetPath(p)
}

var unixPathOps = osPathOps{
	homeSeps:     "/",
	isAbs:        func(p string) bool { return strings.HasPrefix(p, "/") },
	isForeignAbs: wirepath.IsWinDrivePath,
	isLocalArg: func(arg string) bool {
		return strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../")
	},
	clean: path.Clean,
	join:  func(cwd, rel string) string { return path.Join(cwd, rel) },
}

var winPathOps = osPathOps{
	windows:      true,
	homeSeps:     `/\`,
	isAbs:        func(p string) bool { return wirepath.IsWinDrivePath(p) || strings.HasPrefix(p, `\\`) },
	isForeignAbs: func(p string) bool { return strings.HasPrefix(p, "/") },
	isLocalArg: func(arg string) bool {
		return unixPathOps.isLocalArg(arg) ||
			strings.HasPrefix(arg, `\`) || strings.HasPrefix(arg, `.\`) || strings.HasPrefix(arg, `..\`) ||
			(len(arg) >= 2 && wirepath.IsASCIIAlpha(arg[0]) && arg[1] == ':')
	},
	clean: cleanWinPath,
	join: func(cwd, rel string) string {
		if strings.HasPrefix(rel, `\`) && wirepath.IsWinDrivePath(cwd) {
			return cleanWinPath(cwd[:2] + rel)
		}
		return cleanWinPath(cwd + `\` + rel)
	},
}

func osPaths(goos string) osPathOps {
	if goos == "windows" {
		return winPathOps
	}
	return unixPathOps
}

func (o osPathOps) isHomeArg(raw string) bool {
	return raw == "~" || strings.HasPrefix(raw, "~/") || (o.windows && strings.HasPrefix(raw, `~\`))
}

func (o osPathOps) isDriveRelative(p string) bool {
	return o.windows && len(p) >= 2 && wirepath.IsASCIIAlpha(p[0]) && p[1] == ':' && !wirepath.IsWinDrivePath(p)
}

type targetKind uint8

const (
	targetLocal targetKind = iota
	targetRemote
)

type parsedEndpoint struct {
	kind   targetKind
	peer   string
	rawSub string
	local  string
}

func parseEndpoint(arg string, afterDash bool, resolveCaller, resolveCwd func() string, goos string) (parsedEndpoint, error) {
	mPeer, mSub, kind := wirepath.SplitNetNPath(arg)
	switch kind {
	case wirepath.MountInvalid:
		return parsedEndpoint{}, fmt.Errorf("invalid mount path %q", arg)
	case wirepath.MountRoot:
		return parsedEndpoint{}, fmt.Errorf("missing peer name in mount path %q", arg)
	case wirepath.MountPeer:
		return parsedEndpoint{kind: targetRemote, peer: mPeer, rawSub: wirepath.StripNetNHome(mSub)}, nil
	}
	ops := osPaths(goos)
	if !ops.isLocalArg(arg) && strings.Contains(arg, ":") {
		p, sub, err := parsePeerColonTarget(arg, resolveCaller, resolveCwd)
		if err != nil {
			return parsedEndpoint{}, err
		}
		return parsedEndpoint{kind: targetRemote, peer: p, rawSub: sub}, nil
	}
	if (afterDash || arg != "-") && !strings.HasPrefix(arg, "/") && !ops.isAbs(arg) {
		var cwd string
		if resolveCwd != nil {
			cwd = resolveCwd()
		}
		jmPeer, jmSub, kind := wirepath.JoinNetNPath(cwd, arg)
		switch kind {
		case wirepath.MountInvalid:
			return parsedEndpoint{}, fmt.Errorf("invalid mount path %q", arg)
		case wirepath.MountRoot:
			return parsedEndpoint{}, fmt.Errorf("missing peer name in mount path %q", arg)
		case wirepath.MountPeer:
			return parsedEndpoint{kind: targetRemote, peer: jmPeer, rawSub: wirepath.StripNetNHome(jmSub)}, nil
		}
	}
	return parsedEndpoint{kind: targetLocal, local: arg}, nil
}

func peerFromMountPath(cwd string) (peer string, isMount bool, err error) {
	mPeer, _, kind := wirepath.SplitNetNPath(cwd)
	switch kind {
	case wirepath.MountNone:
		return "", false, nil
	case wirepath.MountInvalid:
		return "", true, usageErrorf("invalid mount path %q", cwd)
	case wirepath.MountRoot:
		return "", true, proto.BadInputf("'.' requires a peer directory under /n/<peer>")
	default:
		return mPeer, true, nil
	}
}

func newLazyCwd() func() string {
	return sync.OnceValue(func() string {
		rawCwd, _ := os.Getwd()
		return wirepath.ResolveMountedCwd(rawCwd)
	})
}

func resolvePeerArg(rawPeer string, resolveCwd, resolveCaller func() string) (peerName, resolvedCwd string, err error) {
	switch rawPeer {
	case ":":
		var caller string
		if resolveCaller != nil {
			caller = strings.TrimSpace(resolveCaller())
		}
		if caller == "" {
			return "", "", proto.BadInputf("':' requires $YO_CALLER")
		}
		return caller, "", nil
	case ".":
		var cwd string
		if resolveCwd != nil {
			cwd = resolveCwd()
		}
		if cwd == "" {
			return "", "", proto.BadInputf("cannot resolve '.': empty working directory")
		}
		if p, isMount, err := peerFromMountPath(cwd); isMount {
			return p, cwd, err
		}
		return "self", cwd, nil
	default:
		return rawPeer, "", nil
	}
}

func parsePeerColonTarget(raw string, resolveCaller, resolveCwd func() string) (peerName, sub string, err error) {
	rawPeer, sub, hasColon := strings.Cut(raw, ":")
	if !hasColon {
		return "", "", fmt.Errorf("missing peer prefix in %q", raw)
	}
	peerName = strings.TrimSpace(rawPeer)
	switch peerName {
	case "":
		if resolveCaller != nil {
			peerName = strings.TrimSpace(resolveCaller())
		}
		if peerName == "" {
			return "", "", errors.New("':' requires $YO_CALLER")
		}
		if strings.Contains(peerName, "/") || peerName == "." || peerName == ".." {
			return "", "", fmt.Errorf("invalid caller peer %q", peerName)
		}
	case ".":
		p, _, err := resolvePeerArg(".", resolveCwd, resolveCaller)
		if err != nil {
			return "", "", err
		}
		peerName = p
	default:
		if strings.Contains(peerName, "/") || peerName == ".." {
			return "", "", fmt.Errorf("invalid peer name %q", rawPeer)
		}
	}
	return peerName, sub, nil
}
