package fwd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	maxFwdStreams = 2048

	forwardSpecFmt = "invalid forward spec %q (want port, lport:rport, [bind:]lport:host:rport, unix:/p:<remote>)"
)

type netTarget struct {
	network string
	addr    string
}

func (t netTarget) String() string {
	switch t.network {
	case "unix":
		return "unix:" + t.addr
	case "npipe":
		return "npipe:" + t.addr
	default:
		return t.addr
	}
}

func hasCtlChar(s string) bool {
	return strings.ContainsAny(s, "\x00\t\r\n")
}

func parsePort(s string) (int, error) {
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 {
		return 0, proto.BadInputf("invalid port %q (must be 1..65535)", s)
	}
	return port, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func cleanUnixSocketPath(p, raw, label string) (string, error) {
	if !filepath.IsAbs(p) && !wirepath.IsAbsTargetPath(p) {
		return "", proto.BadInputf("%s path %q must be absolute", label, raw)
	}
	var clean string
	if wirepath.IsAbsTargetPath(p) {
		clean = wirepath.CleanTargetPath(p)
	} else {
		clean = filepath.Clean(p)
	}
	if clean == "/" {
		return "", proto.BadInputf("invalid %s path %q", label, raw)
	}
	if wirepath.IsNetNPath(clean) {
		return "", proto.BadInputf("refusing %s path inside /n: %q", label, raw)
	}
	return clean, nil
}

func parseNetTarget(raw string) (netTarget, error) {
	if hasCtlChar(raw) {
		return netTarget{}, proto.BadInputf("invalid dial address %q", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return netTarget{}, proto.BadInputf("invalid dial address %q", raw)
	}
	if p, ok := strings.CutPrefix(s, "unix:"); ok {
		clean, err := cleanUnixSocketPath(strings.TrimSpace(p), raw, "unix dial")
		if err != nil {
			return netTarget{}, err
		}
		return netTarget{network: "unix", addr: clean}, nil
	}
	if p, ok := strings.CutPrefix(s, "npipe:"); ok {
		p = strings.TrimSpace(p)
		const prefix = `\\.\pipe\`
		if len(p) <= len(prefix) || !strings.EqualFold(p[:len(prefix)], prefix) {
			return netTarget{}, proto.BadInputf("named pipe path %q must start with \\\\.\\pipe\\<name>", p)
		}
		name := p[len(prefix):]
		if name == "." || name == ".." || strings.ContainsAny(name, "\\/:") || strings.HasSuffix(name, ".") {
			return netTarget{}, proto.BadInputf("invalid named pipe path %q", p)
		}
		return netTarget{network: "npipe", addr: prefix + name}, nil
	}
	s = strings.TrimSpace(strings.TrimPrefix(s, "tcp:"))
	host, portStr, err := net.SplitHostPort(s)
	if err != nil || host == "" {
		return netTarget{}, proto.BadInputf("invalid dial addr %q (want host:port, unix:/path, npipe:\\\\.\\pipe\\name)", raw)
	}
	port, err := parsePort(portStr)
	if err != nil {
		return netTarget{}, err
	}
	return netTarget{network: "tcp", addr: net.JoinHostPort(host, strconv.Itoa(port))}, nil
}

func splitUnixFwdSpec(rest string) (localPath, rem string, ok bool) {
	cutIdx := -1
	for _, marker := range []string{":unix:", ":npipe:"} {
		if idx := strings.Index(rest, marker); idx >= 0 && (cutIdx < 0 || idx < cutIdx) {
			cutIdx = idx
		}
	}
	if cutIdx >= 0 {
		return rest[:cutIdx], rest[cutIdx+1:], rest[:cutIdx] != ""
	}
	if wirepath.IsWinDrivePath(rest) {
		tail, r, ok := strings.Cut(rest[2:], ":")
		if !ok || r == "" {
			return "", "", false
		}
		return rest[:2] + tail, r, true
	}
	localPath, rem, ok = strings.Cut(rest, ":")
	if !ok || localPath == "" || rem == "" {
		return "", "", false
	}
	return localPath, rem, true
}

func parseRemoteTarget(rem string) (string, error) {
	if port, err := parsePort(rem); err == nil {
		return net.JoinHostPort("localhost", strconv.Itoa(port)), nil
	}
	t, err := parseNetTarget(rem)
	if err != nil {
		return "", err
	}
	return t.String(), nil
}

func parseHostPortTarget(bind, lportStr, rem string) (netTarget, string, error) {
	lport, err := parsePort(lportStr)
	if err != nil {
		return netTarget{}, "", err
	}
	remTarget, err := parseRemoteTarget(rem)
	if err != nil {
		return netTarget{}, "", err
	}
	return netTarget{network: "tcp", addr: net.JoinHostPort(bind, strconv.Itoa(lport))}, remTarget, nil
}

func hasDotDotSeg(p string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(p, `\`, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func parseUnixListenPath(localPath string) (string, error) {
	if hasCtlChar(localPath) {
		return "", proto.BadInputf("invalid unix socket path %q", localPath)
	}
	after, isHomeRel := strings.CutPrefix(localPath, "~/")
	if !isHomeRel {
		after, isHomeRel = strings.CutPrefix(localPath, `~\`)
	}
	if isHomeRel {
		norm := strings.ReplaceAll(after, `\`, "/")
		cleanRel := filepath.ToSlash(filepath.Clean(norm))
		if after == "" || hasDotDotSeg(norm) || cleanRel == "." || cleanRel == "/" {
			return "", proto.BadInputf("invalid unix socket path %q", localPath)
		}
		home := sys.UserHomeDir()
		if home == "" {
			return "", fmt.Errorf("expand %q: home directory unavailable", localPath)
		}
		localPath = filepath.Join(home, filepath.FromSlash(cleanRel))
	}
	return cleanUnixSocketPath(localPath, localPath, "unix socket")
}

func parseFwdSpec(raw string) (listen netTarget, remoteAddr string, err error) {
	if hasCtlChar(raw) {
		return netTarget{}, "", proto.BadInputf("invalid forward spec %q", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return netTarget{}, "", proto.BadInputf("invalid forward spec %q", raw)
	}
	if rest, ok := strings.CutPrefix(s, "unix:"); ok {
		localPath, rem, ok := splitUnixFwdSpec(rest)
		if !ok {
			return netTarget{}, "", proto.BadInputf("invalid forward spec %q (expected unix:/local.sock:<remote>)", raw)
		}
		localPath, err := parseUnixListenPath(localPath)
		if err != nil {
			return netTarget{}, "", err
		}
		remTarget, derr := parseRemoteTarget(rem)
		if derr != nil {
			return netTarget{}, "", derr
		}
		return netTarget{network: "unix", addr: localPath}, remTarget, nil
	}
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]:")
		if end <= 1 {
			return netTarget{}, "", proto.BadInputf("invalid forward spec %q", raw)
		}
		bind := s[1:end]
		lportStr, rem, ok := strings.Cut(s[end+2:], ":")
		if !ok {
			return netTarget{}, "", proto.BadInputf("invalid forward spec %q", raw)
		}
		return parseHostPortTarget(bind, lportStr, rem)
	}

	first, rest, ok := strings.Cut(s, ":")
	if !ok {
		port, perr := parsePort(s)
		if perr != nil {
			return netTarget{}, "", perr
		}
		addr := net.JoinHostPort("localhost", strconv.Itoa(port))
		return netTarget{network: "tcp", addr: addr}, addr, nil
	}
	if first == "" || rest == "" {
		return netTarget{}, "", proto.BadInputf(forwardSpecFmt, raw)
	}
	if isAllDigits(first) {
		return parseHostPortTarget("localhost", first, rest)
	}
	lportStr, rem, ok := strings.Cut(rest, ":")
	if !ok || lportStr == "" || rem == "" {
		return netTarget{}, "", proto.BadInputf(forwardSpecFmt, raw)
	}
	return parseHostPortTarget(first, lportStr, rem)
}

// listenLoopback binds loopback TCP listeners on port, binding both 127.0.0.1
// and [::1] on the same port when IPv6 loopback is available.
func listenLoopback(ctx context.Context, port int) ([]net.Listener, int, error) {
	if port < 1 || port > 65535 {
		return nil, 0, proto.BadInputf("invalid port %d (must be 1..65535)", port)
	}
	var lc net.ListenConfig
	l4, err4 := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err4 != nil {
		if !isAddrFamilyUnavailable(err4) {
			return nil, 0, err4
		}
		l6, err6 := lc.Listen(ctx, "tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
		if err6 != nil {
			return nil, 0, err6
		}
		return []net.Listener{l6}, l6.Addr().(*net.TCPAddr).Port, nil
	}
	boundPort := l4.Addr().(*net.TCPAddr).Port
	l6, err6 := lc.Listen(ctx, "tcp6", net.JoinHostPort("::1", strconv.Itoa(boundPort)))
	if err6 == nil {
		return []net.Listener{l4, l6}, boundPort, nil
	}
	if isAddrFamilyUnavailable(err6) {
		return []net.Listener{l4}, boundPort, nil
	}
	_ = l4.Close()
	return nil, 0, err6
}

func listenTCP(ctx context.Context, addr string) ([]net.Listener, string, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", err
	}
	if strings.EqualFold(host, "localhost") {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, "", err
		}
		lns, bound, err := listenLoopback(ctx, port)
		if err != nil {
			return nil, "", err
		}
		return lns, "localhost:" + strconv.Itoa(bound), nil
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, "", err
	}
	return []net.Listener{ln}, ln.Addr().String(), nil
}

func closeListeners(lns []net.Listener) {
	for _, ln := range lns {
		_ = ln.Close()
	}
}

func dialTCPTarget(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	if host, port, err := net.SplitHostPort(addr); err == nil && strings.EqualFold(host, "localhost") {
		c, err4 := d.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
		if err4 == nil {
			return c, nil
		}
		if ctx.Err() == nil && (isConnRefused(err4) || isAddrFamilyUnavailable(err4)) {
			c6, err6 := d.DialContext(ctx, "tcp6", net.JoinHostPort("::1", port))
			if err6 == nil {
				return c6, nil
			}
			if !isAddrFamilyUnavailable(err6) {
				return nil, err6
			}
		}
		return nil, err4
	}
	return d.DialContext(ctx, "tcp", addr)
}

func dialTarget(ctx context.Context, t netTarget) (net.Conn, peer.Status, error) {
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var (
		c   net.Conn
		err error
	)
	switch t.network {
	case "unix":
		c, err = dialUnix(dctx, t.addr)
	case "npipe":
		c, err = dialNamedPipe(dctx, t.addr)
	default:
		c, err = dialTCPTarget(dctx, t.addr)
		if err == nil {
			peer.SetNoDelay(c)
		}
	}
	if err == nil {
		return c, peer.StatusOK, nil
	}
	if _, ok := errors.AsType[proto.InputError](err); ok {
		return nil, peer.StatusBadRequest, err
	}
	if errors.Is(err, os.ErrNotExist) || isConnRefused(err) {
		return nil, peer.StatusNotFound, err
	}
	return nil, peer.StatusBadGateway, err
}

// Server handles port and socket forwarding (OpNetDial) streams.
type Server struct {
	gate *peer.StreamGate
}

// NewServer returns a forwarding server bound to gate.
func NewServer(gate *peer.StreamGate) *Server {
	return &Server{gate: gate}
}

func (s *Server) RegisterHandlers(rt *peer.Router) {
	rt.Handle(peer.OpNetDial, peer.RouteAuto, peer.FlagStream, s.serveDial)
}

func (s *Server) dialAndSplice(ctx context.Context, w *peer.Responder, target netTarget, peerIP netip.Addr) {
	dst, code, err := dialTarget(ctx, target)
	if err != nil {
		w.Error(code, err.Error())
		return
	}
	untrackDst, ok := s.gate.TrackPeer(dst, peerIP)
	if !ok {
		w.Error(peer.StatusUnavailable, "node is paused")
		return
	}
	defer untrackDst()

	peerConn, err := w.AcceptStream(nil)
	if err != nil {
		_ = dst.Close()
		return
	}
	untrackPeer, ok := s.gate.TrackPeer(peerConn, peerIP)
	if !ok {
		_ = dst.Close()
		return
	}
	defer untrackPeer()

	peer.SpliceHalfClose(peerConn, dst)
}

func (s *Server) serveDial(caller peer.Peer, w *peer.Responder, r *peer.Request) {
	var rawTarget string
	if !peer.ReadMetaExact(r.Meta, &rawTarget) {
		w.Error(peer.StatusBadRequest, "malformed net meta")
		return
	}
	target, err := parseNetTarget(rawTarget)
	if err != nil {
		w.Error(peer.StatusBadRequest, err.Error())
		return
	}
	if s.gate.Paused() {
		w.Error(peer.StatusUnavailable, "node is paused")
		return
	}
	s.dialAndSplice(r.Context(), w, target, caller.IP)
}

// ServeListener accepts connections on ln and splices each to dialRemote.
func ServeListener(ctx context.Context, ln net.Listener, dialRemote func(context.Context) (net.Conn, error)) error {
	lctx, lcancel := context.WithCancel(ctx)
	stopLn := context.AfterFunc(lctx, func() { _ = ln.Close() })
	var wg sync.WaitGroup
	defer func() {
		stopLn()
		_ = ln.Close()
		lcancel()
		wg.Wait()
	}()

	sem := make(chan struct{}, maxFwdStreams)
	for {
		c, err := peer.AcceptConn(lctx.Done(), ln)
		if c == nil {
			return err
		}

		select {
		case sem <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		peer.SetNoDelay(c)
		wg.Add(1)
		go func(local net.Conn) {
			defer func() {
				<-sem
				wg.Done()
			}()
			remote, derr := dialRemote(lctx)
			if derr != nil {
				_ = local.Close()
				return
			}
			stopConn := context.AfterFunc(lctx, func() {
				_ = remote.Close()
				_ = local.Close()
			})
			peer.SpliceHalfClose(local, remote)
			stopConn()
		}(c)
	}
}

// RunClients opens local forward listeners for specs and proxies to peerName.
func RunClients(ctx context.Context, socketPath, peerName string, specs []string, errw io.Writer) error {
	if len(specs) == 0 {
		return proto.BadInputf("forward specs required")
	}
	if len(peerName) > peer.MaxMetaBytes {
		return proto.BadInputf("peer name exceeds %d-byte metadata limit", peer.MaxMetaBytes)
	}
	type parsedSpec struct {
		listen netTarget
		remote string
	}
	parsed := make([]parsedSpec, len(specs))
	for i, spec := range specs {
		listen, remoteAddr, err := parseFwdSpec(spec)
		if err != nil {
			return err
		}
		if len(remoteAddr) > peer.MaxMetaBytes || 2+len(peerName)+2+len(remoteAddr) > peer.MaxMetaBytes {
			return proto.BadInputf("forward spec exceeds %d-byte metadata limit", peer.MaxMetaBytes)
		}
		parsed[i] = parsedSpec{listen: listen, remote: remoteAddr}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type binding struct {
		lns    []net.Listener
		label  string
		remote string
	}
	bindings := make([]binding, 0, len(parsed))
	closeAll := func() {
		for _, b := range bindings {
			closeListeners(b.lns)
		}
	}
	for _, ps := range parsed {
		var (
			lns   []net.Listener
			label string
			err   error
		)
		if ps.listen.network == "unix" {
			var ln net.Listener
			ln, err = listenUnix(ps.listen.addr)
			if err == nil {
				lns = []net.Listener{ln}
				label = ln.Addr().String()
			}
		} else {
			lns, label, err = listenTCP(ctx, ps.listen.addr)
		}
		if err != nil {
			closeAll()
			return err
		}
		bindings = append(bindings, binding{lns: lns, label: label, remote: ps.remote})
	}
	if errw != nil {
		for _, b := range bindings {
			fmt.Fprintf(errw, "fwd: %s -> %s:%s\n", b.label, peerName, b.remote)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	client := peer.NewLocalClient(socketPath)
	totalLns := 0
	for _, b := range bindings {
		totalLns += len(b.lns)
	}
	errCh := make(chan error, totalLns)
	var (
		errMu sync.Mutex
		wg    sync.WaitGroup
	)
	for _, b := range bindings {
		meta := peer.AppendMeta(nil, b.remote)
		for _, ln := range b.lns {
			wg.Add(1)
			go func(ln net.Listener, meta []byte) {
				defer wg.Done()
				err := ServeListener(runCtx, ln, func(dctx context.Context) (net.Conn, error) {
					c, _, err := client.OpenTargetStream(dctx, peerName, peer.OpNetDial, 0, meta, nil)
					if err != nil && runCtx.Err() == nil && errw != nil {
						errMu.Lock()
						fmt.Fprintf(errw, "fwd: %v\n", err)
						errMu.Unlock()
					}
					return c, err
				})
				if err != nil {
					errCh <- err
					cancel()
				}
			}(ln, meta)
		}
	}

	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}
