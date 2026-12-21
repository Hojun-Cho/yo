package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func resolveSelfPlumb(cleanNPath, rest string) (string, error) {
	localPath, _, err := wirepath.ResolveSelfExportPath(rest, sys.UserHomeDir(), false)
	if err != nil {
		if errors.Is(err, wirepath.ErrNotExported) {
			return "", forbiddenError(fmt.Sprintf("open path %q is not exported", cleanNPath))
		}
		if errors.Is(err, syscall.EINVAL) {
			return "", proto.BadInputf("open path %q: %v", cleanNPath, err)
		}
		return "", fmt.Errorf("open %s: %w", cleanNPath, err)
	}
	return localPath, nil
}

// resolvePlumbPath maps an open path (local or /n/<peer>/...) to a host path
// using nm and mountRoot (empty when /n is unmounted), returning mountedPeerRoot
// when the path points into a remote peer's mount tree.
func resolvePlumbPath(target string, nm peer.Net, mountRoot string) (resolved, mountedPeerRoot string, err error) {
	nTarget := wirepath.NormalizeNetNPath(target)
	pName, rest, ok := proto.SplitPlumbNPath(nTarget)
	if !ok {
		if wirepath.IsNetNPath(nTarget) {
			return "", "", proto.BadInputf("invalid remote /n/ path %q", nTarget)
		}
		return target, "", nil
	}
	if peer.IsSelfQuery(nm, pName) {
		p, err := resolveSelfPlumb(nTarget, rest)
		return p, "", err
	}
	peerLower := strings.ToLower(pName)
	if mountRoot == "" {
		return "", "", fmt.Errorf("/n not mounted: cannot open %q", nTarget)
	}
	peerRoot := filepath.Join(mountRoot, peerLower)
	if rest == "/" {
		return peerRoot, peerRoot, nil
	}
	return filepath.Join(peerRoot, filepath.FromSlash(strings.TrimPrefix(rest, "/"))), peerRoot, nil
}

func (d *Server) openLocalPlumb(ctx context.Context, kind proto.PlumbKind, target string, reveal bool) error {
	var mountedPeerRoot string
	if kind == proto.PlumbPath {
		var mountRoot string
		if d.mountRoot != nil {
			mountRoot = d.mountRoot()
		}
		resolved, peerRoot, err := resolvePlumbPath(target, d.b.Net(), mountRoot)
		if err != nil {
			return err
		}
		target, mountedPeerRoot = resolved, peerRoot
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch kind {
	case proto.PlumbURL:
		reveal = false
	case proto.PlumbPath:
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("open %s: %w", target, err)
		}
		if mountedPeerRoot != "" {
			if err := wirepath.CheckMountedContainment(mountedPeerRoot, target); err != nil {
				return forbiddenError(fmt.Sprintf("open %s: %v", target, err))
			}
		}
	}
	return d.platformPlumb(ctx, kind, target, reveal)
}

func cleanLocalPlumbInput(raw string) string {
	s := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
	return wirepath.NormalizeNetNPath(s)
}

func parseLocalPlumb(raw string) (proto.PlumbKind, string, error) {
	s := cleanLocalPlumbInput(raw)
	if _, isURI := proto.ParsePlumbURIScheme(s); isURI || wirepath.IsNetNPath(s) {
		return proto.ParsePlumbTarget(s)
	}
	s, err := proto.ValidatePlumbText(s)
	if err != nil {
		return 0, "", err
	}
	if !filepath.IsAbs(s) {
		return 0, "", fmt.Errorf("open target %q must be a URI or path", s)
	}
	cleaned := filepath.Clean(s)
	if wirepath.IsOSRootPath(cleaned) {
		return 0, "", errors.New("cannot open root directory")
	}
	if wirepath.IsNetNPath(cleaned) {
		return 0, "", proto.BadInputf("invalid open path %q", s)
	}
	return proto.PlumbPath, cleaned, nil
}

// plumbTargetForPeer rewrites an absolute local path to /n/<selfShort>/... so
// a remote peer can open it through its mount.
func plumbTargetForPeer(raw, selfShort string) (string, error) {
	s := cleanLocalPlumbInput(raw)
	if _, isURI := proto.ParsePlumbURIScheme(s); isURI || wirepath.IsNetNPath(s) {
		return s, nil
	}
	if !filepath.IsAbs(s) {
		return s, nil
	}
	if selfShort == "" {
		return "", errors.New("peer node unavailable; cannot map local path to /n/")
	}
	cleanTarget := filepath.Clean(s)
	if wirepath.IsOSRootPath(cleanTarget) {
		return "", errors.New("cannot open root directory")
	}
	if wirepath.IsNetNPath(cleanTarget) {
		return "", proto.BadInputf("invalid open path %q", s)
	}
	wire, ok := wirepath.OSPathToWire(cleanTarget)
	if !ok {
		return "", fmt.Errorf("cannot map local path %q to /n/", cleanTarget)
	}
	return path.Clean("/n/" + selfShort + wire), nil
}

// rewriteInboundPlumb replaces a sender's self-alias in /n/<fromSelf>/... with
// the receiver's local peer name for the caller.
func rewriteInboundPlumb(target, fromSelf, callerShort string) string {
	if fromSelf == "" || callerShort == "" || strings.EqualFold(fromSelf, callerShort) {
		return target
	}
	first, rest, ok := proto.SplitPlumbNPath(target)
	if !ok || !strings.EqualFold(first, fromSelf) {
		return target
	}
	return path.Clean("/n/" + callerShort + rest)
}

func (d *Server) writePlumbBytes(ctx context.Context, body []byte, reveal bool, fromSelf string, caller peer.Peer) (peer.Status, error) {
	if len(body) > proto.MaxPlumbBytes {
		return peer.StatusTooLarge, errors.New("open target too large")
	}
	kind, target, err := proto.ParsePlumbTarget(string(body))
	if err != nil {
		return peer.StatusBadRequest, err
	}
	if kind == proto.PlumbPath {
		target = rewriteInboundPlumb(target, fromSelf, caller.Name)
	}
	if err := d.openLocalPlumb(ctx, kind, target, reveal); err != nil {
		return hostErrRPCStatus(err), err
	}
	return 0, nil
}

func (d *Server) servePlumb(caller peer.Peer, w *peer.Responder, r *peer.Request) {
	reveal := r.Flags&peer.FlagReveal != 0
	if !caller.Local {
		var fromSelf string
		if len(r.Meta) > 0 && !peer.ReadMetaExact(r.Meta, &fromSelf) {
			w.Error(peer.StatusBadRequest, "invalid open meta")
			return
		}
		if st, err := d.writePlumbBytes(r.Context(), r.Body, reveal, strings.TrimSpace(fromSelf), caller); err != nil {
			w.Error(st, err.Error())
			return
		}
		w.OK(0, nil, nil)
		return
	}

	if len(r.Meta) != 0 {
		w.Error(peer.StatusBadRequest, "invalid open meta")
		return
	}
	if len(r.Body) > proto.MaxPlumbBytes {
		w.Error(peer.StatusTooLarge, "open target too large")
		return
	}
	nm := d.b.Net()
	peerQuery := strings.TrimSpace(r.Target)
	raw := string(r.Body)

	if peer.IsSelfQuery(nm, peerQuery) {
		kind, target, err := parseLocalPlumb(raw)
		if err != nil {
			w.Error(peer.StatusBadRequest, err.Error())
			return
		}
		if err := d.openLocalPlumb(r.Context(), kind, target, reveal); err != nil {
			w.Error(hostErrRPCStatus(err), err.Error())
			return
		}
		w.OK(0, nil, nil)
		return
	}

	p, err := peer.ResolvePeerNode(nm, peerQuery)
	if err != nil {
		w.Error(peer.StatusBadRequest, err.Error())
		return
	}
	translated, err := plumbTargetForPeer(raw, nm.Self.Name)
	if err != nil {
		w.Error(peer.StatusBadRequest, err.Error())
		return
	}
	_, target, err := proto.ParsePlumbTarget(translated)
	if err != nil {
		w.Error(peer.StatusBadRequest, err.Error())
		return
	}

	flags := r.Flags & peer.FlagReveal
	var meta []byte
	if nm.Self.Name != "" {
		meta = peer.AppendMeta(nil, nm.Self.Name)
	}
	peer.ProxyCall(w, r, d.dialPeer, p.Addr, peer.OpOpen, flags, meta, []byte(target), proto.HeaderTimeout)
}
