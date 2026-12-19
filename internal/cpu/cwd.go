package cpu

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func (d *Server) resolveCPUSpawnSpec(caller cpuCaller, req cpuHandshake) (spawnSpec, error) {
	if err := validateExtraEnv(req.ExtraEnv); err != nil {
		return spawnSpec{}, err
	}
	targetDir, err := d.resolveTargetDir(caller, req)
	if err != nil {
		return spawnSpec{}, err
	}
	return spawnSpec{
		Caller:   caller.name,
		Cwd:      targetDir,
		Term:     sanitizeTerm(req.Term),
		Cmd:      req.Cmd,
		ExtraEnv: slices.Clone(req.ExtraEnv),
		PTY:      req.PTY,
		Rows:     req.Rows,
		Cols:     req.Cols,
	}, nil
}

func (d *Server) resolveTargetDir(caller cpuCaller, req cpuHandshake) (string, error) {
	var mountRoot string
	if d.ft != nil {
		mountRoot, _ = d.ft.MountRoot()
	}
	dir, err := resolveCwd(strings.TrimSpace(req.Cwd), d.b.Net(), caller.direct, caller.directSelf, mountRoot, req.RequireCwd)
	if err != nil {
		if req.RequireCwd || len(req.Cmd) > 0 {
			return "", err
		}
		return "", nil
	}
	return dir, nil
}

// resolveMountedPeerDir maps wireSub on peerName into mountRoot/<peer>/...,
// requiring a dialable peer and symlink containment inside that peer's mount root.
func resolveMountedPeerDir(nm peer.Net, mountRoot, peerName, wireSub string) (string, error) {
	if mountRoot == "" {
		return "", errors.New("/n is not mounted")
	}
	p, err := peer.ResolvePeerNode(nm, peerName)
	if err != nil {
		return "", err
	}
	peerRoot := filepath.Join(mountRoot, strings.ToLower(p.Name))
	cand := filepath.Join(peerRoot, filepath.FromSlash(strings.TrimPrefix(wireSub, "/")))
	fi, err := os.Stat(cand)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", cand)
	}
	realRoot, err := filepath.EvalSymlinks(peerRoot)
	if err != nil {
		return "", err
	}
	realCand, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return "", err
	}
	if realCand != realRoot && !strings.HasPrefix(realCand, realRoot+string(filepath.Separator)) {
		return "", fmt.Errorf("escapes %s", peerRoot)
	}
	return cand, nil
}

// resolveCwd maps a caller's rawCwd (/n/<peer>/... or local path) to a local
// directory on the executing host, returning "" to fall back to the home dir
// unless requireCwd is true.
func resolveCwd(rawCwd string, nm peer.Net, callerPeer string, callerIsSelf bool, mountRoot string, requireCwd bool) (string, error) {
	if rawCwd == "" {
		if requireCwd {
			return "", errors.New("working directory is required")
		}
		return "", nil
	}
	if strings.ContainsAny(rawCwd, "\x00\r\n") {
		if requireCwd {
			return "", fmt.Errorf("working directory %q: invalid path", rawCwd)
		}
		return "", nil
	}
	var cand, label string
	peerSeg, sub, isMount, ok := wirepath.SplitNetNPath(rawCwd)
	if isMount {
		if !ok {
			return "", fmt.Errorf("working directory %q: invalid mount path", rawCwd)
		}
		if peerSeg == "" {
			if requireCwd {
				return "", fmt.Errorf("working directory %q requires a peer under /n/<peer>", rawCwd)
			}
			return "", nil
		}
		if peer.IsSelfQuery(nm, peerSeg) {
			if runtime.GOOS == "windows" && sub == "/" {
				if requireCwd {
					return "", fmt.Errorf("working directory %q is not exported on %s", wirepath.NormalizeNetNPath(rawCwd), peerSeg)
				}
				return "", nil
			}
			norm := wirepath.NormalizeNetNPath(rawCwd)
			_, realDir, err := fs.ResolveSelfExportPath(sub, true)
			if err != nil {
				if errors.Is(err, fs.ErrNotExported) {
					return "", fmt.Errorf("working directory %q is not exported on %s", norm, peerSeg)
				}
				return "", fmt.Errorf("working directory %q: %w", norm, err)
			}
			cand, label = realDir, norm
		} else if callerIsSelf {
			cand = filepath.Clean(rawCwd)
			label = cand
		} else {
			dir, err := resolveMountedPeerDir(nm, mountRoot, peerSeg, sub)
			if err != nil {
				if requireCwd {
					return "", fmt.Errorf("working directory %q: %w", rawCwd, err)
				}
				return "", nil
			}
			return dir, nil
		}
	} else if callerIsSelf {
		if !filepath.IsAbs(rawCwd) {
			if requireCwd {
				return "", fmt.Errorf("working directory %q must be absolute", rawCwd)
			}
			return "", nil
		}
		cand, label = rawCwd, rawCwd
	} else {
		var wireSub string
		if wirepath.IsWinDrivePath(rawCwd) {
			var ok bool
			if wireSub, ok = wirepath.WinOSToWire(rawCwd); !ok {
				if requireCwd {
					return "", fmt.Errorf("working directory %q: invalid path", rawCwd)
				}
				return "", nil
			}
		} else if strings.HasPrefix(rawCwd, "/") {
			wireSub = path.Clean(rawCwd)
		} else {
			if requireCwd {
				return "", fmt.Errorf("working directory %q must be absolute", rawCwd)
			}
			return "", nil
		}
		dir, err := resolveMountedPeerDir(nm, mountRoot, callerPeer, wireSub)
		if err != nil {
			if requireCwd {
				return "", fmt.Errorf("working directory %q: %w", rawCwd, err)
			}
			return "", nil
		}
		return dir, nil
	}
	fi, err := os.Stat(cand)
	if err != nil {
		return "", fmt.Errorf("working directory %q: %w", label, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("working directory %q is not a directory", label)
	}
	return cand, nil
}
