package peer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

var peerKeepAlive = net.KeepAliveConfig{
	Enable:   true,
	Idle:     2 * time.Hour,
	Interval: 75 * time.Second,
	Count:    9,
}

type Config struct {
	StateDir   string
	ListenAddr string
	SelfName   string
	Gate       *StreamGate
	LocalIPs   func() ([]netip.Addr, error)
	Dial       func(ctx context.Context, network, addr string) (net.Conn, error)
	Logf       Logf
}

type nodeState uint8

const (
	nodeIdle nodeState = iota
	nodeListening
	nodeServing
	nodeClosed
)

var errNoSelfMatch = errors.New("no local interface matches any entry")

func IsDeferredListenErr(err error) bool {
	return errors.Is(err, errNoSelfMatch) || isAddrNotAvail(err)
}

func deriveLocalIP(cfgListen string, hostPrefixes []netip.Prefix, self Peer) netip.Addr {
	if cfgListen != "" {
		if ip, _, _, err := parseHostIP(cfgListen); err == nil && ip.IsValid() && !ip.IsUnspecified() {
			return ip
		}
	}
	if self.IP.IsValid() && hasHostIP(hostPrefixes, self.IP) {
		return self.IP
	}
	return netip.Addr{}
}

type peerSnapshot struct {
	hostPrefixes []netip.Prefix
	peersErr     error
	self         Peer
	peers        []Peer
	byIP         map[netip.Addr]int
	peerOS       map[string]string
}

// Node manages peer table snapshots, peer TCP listeners, and outbound peer dials.
type Node struct {
	stateDir        string
	cfgListen       string
	cfgSelfName     string
	localPrefixesFn func() ([]netip.Prefix, error)
	logf            Logf
	dial            func(ctx context.Context, network, addr string) (net.Conn, error)
	gate            *StreamGate

	peersMu    sync.Mutex
	pinnedSelf string
	snap       atomic.Pointer[peerSnapshot]

	syncMu      sync.Mutex
	mu          sync.Mutex
	state       nodeState
	peerLn      net.Listener
	bindAddr    string
	listenAddr  string
	localIP     netip.Addr
	srvCtx      context.Context
	srvCancel   context.CancelFunc
	peerHandler func(*Responder, *Request)
	peerCancel  context.CancelFunc
	peerWG      sync.WaitGroup
}

func buildHostPrefixes(raw []netip.Prefix, cfgListen string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(raw)+1)
	for _, p := range raw {
		ip := p.Addr().Unmap()
		if !ip.IsValid() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		bits := p.Bits()
		if bits < 0 || bits > ip.BitLen() {
			bits = ip.BitLen()
		}
		prefixes = append(prefixes, netip.PrefixFrom(ip, bits))
	}
	if cfgListen != "" {
		if lip, _, _, err := parseHostIP(cfgListen); err == nil && lip.IsValid() && !lip.IsUnspecified() {
			if !lip.IsLoopback() && !lip.IsMulticast() && !hasHostIP(prefixes, lip) {
				prefixes = append(prefixes, netip.PrefixFrom(lip, lip.BitLen()))
			}
		}
	}
	slices.SortFunc(prefixes, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	prefixes = slices.Compact(prefixes)
	return prefixes
}

// NewNode loads the peers table in cfg.StateDir and initializes a Node.
func NewNode(cfg Config) (*Node, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("yo: StateDir is required")
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	cfgListen := strings.TrimSpace(cfg.ListenAddr)
	cfgSelfName := strings.ToLower(strings.TrimSpace(cfg.SelfName))

	localPrefixesFn := localInterfacePrefixes
	if cfg.LocalIPs != nil {
		fn := cfg.LocalIPs
		localPrefixesFn = func() ([]netip.Prefix, error) {
			ips, err := fn()
			if err != nil {
				return nil, err
			}
			out := make([]netip.Prefix, 0, len(ips))
			for _, raw := range ips {
				ip := raw.Unmap()
				if ip.IsValid() {
					out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
				}
			}
			return out, nil
		}
	}
	var rawPrefixes []netip.Prefix
	if ps, err := localPrefixesFn(); err == nil {
		rawPrefixes = ps
	}
	hostPrefixes := buildHostPrefixes(rawPrefixes, cfgListen)
	var pinnedSelf string
	if cfgSelfName == "" {
		if _, err := os.Stat(PeersPath(cfg.StateDir)); errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(selfPath(cfg.StateDir))
		} else {
			pinnedSelf = LoadSelfName(cfg.StateDir)
		}
	}

	n := &Node{
		stateDir:        cfg.StateDir,
		cfgListen:       cfgListen,
		cfgSelfName:     cfgSelfName,
		localPrefixesFn: localPrefixesFn,
		logf:            logf,
		dial:            cfg.Dial,
		gate:            cfg.Gate,
		pinnedSelf:      pinnedSelf,
		listenAddr:      cfgListen,
	}
	n.snap.Store(&peerSnapshot{
		hostPrefixes: hostPrefixes,
		byIP:         map[netip.Addr]int{},
		peerOS:       map[string]string{},
	})
	if n.gate != nil {
		n.gate.setPeerAllow(n.allowsPeerIP)
	}
	s, _ := n.reloadPeers(false)
	n.localIP = deriveLocalIP(cfgListen, s.hostPrefixes, s.self)
	return n, nil
}

func hasHostIP(prefixes []netip.Prefix, ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	for _, p := range prefixes {
		if p.Addr() == ip {
			return true
		}
	}
	return false
}

func (n *Node) allowsPeerIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	_, ok := n.snap.Load().byIP[ip.Unmap()]
	return ok
}

func (n *Node) revokeUnlisted() {
	if n.gate != nil {
		n.gate.revokeUnlisted()
	}
}

func (n *Node) reloadPeers(refreshIPs bool) (*peerSnapshot, error) {
	n.peersMu.Lock()
	prev := n.snap.Load()
	next, err := n.reloadPeersLocked(refreshIPs)
	n.peersMu.Unlock()
	if next != prev {
		n.revokeUnlisted()
	}
	return next, err
}

func (n *Node) reloadPeersLocked(refreshIPs bool) (*peerSnapshot, error) {
	p := PeersPath(n.stateDir)
	cur := n.snap.Load()
	hostPrefixes := cur.hostPrefixes
	prefixesChanged := false
	if refreshIPs {
		if ps, err := n.localPrefixesFn(); err == nil {
			nextPrefixes := buildHostPrefixes(ps, n.cfgListen)
			if !slices.Equal(nextPrefixes, hostPrefixes) {
				hostPrefixes = nextPrefixes
				prefixesChanged = true
			}
		}
	}
	storeClone := func(edit func(*peerSnapshot)) *peerSnapshot {
		cp := *cur
		cp.hostPrefixes = hostPrefixes
		if edit != nil {
			edit(&cp)
		}
		n.snap.Store(&cp)
		return &cp
	}

	data, readErr := readSmallFile(p)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			if n.pinnedSelf != "" {
				n.pinnedSelf = ""
				_ = os.Remove(selfPath(n.stateDir))
			}
			next := &peerSnapshot{
				hostPrefixes: hostPrefixes,
				byIP:         map[netip.Addr]int{},
				peerOS:       map[string]string{},
			}
			n.snap.Store(next)
			return next, nil
		}
		n.logf("yo: read %s: %v", p, readErr)
		if prefixesChanged {
			return storeClone(nil), readErr
		}
		return cur, readErr
	}

	parsed, perr := parsePeersFile(data)
	if perr != nil {
		n.logf("yo: ignore invalid %s: %v", p, perr)
		return storeClone(func(cp *peerSnapshot) {
			cp.peersErr = perr
		}), perr
	}

	var self Peer
	remotes := make([]Peer, 0, len(parsed))
	for _, e := range parsed {
		if hasHostIP(hostPrefixes, e.IP) {
			if self.Valid() {
				err := fmt.Errorf("peers: multiple entries match local IPs (%s, %s)", self.Name, e.Name)
				n.logf("yo: ignore %v", err)
				return storeClone(func(cp *peerSnapshot) {
					cp.peersErr = err
				}), err
			}
			self = e
			continue
		}
		remotes = append(remotes, e)
	}
	if self.Valid() && n.cfgSelfName == "" && self.Name != n.pinnedSelf {
		if err := saveSelfName(n.stateDir, self.Name); err != nil {
			n.logf("yo: save self name: %v", err)
		} else {
			n.pinnedSelf = self.Name
		}
	}
	if !self.Valid() {
		idx := -1
		if cur.self.Valid() && cur.self.IP.IsValid() {
			for i, e := range remotes {
				if e.IP == cur.self.IP {
					idx = i
					break
				}
			}
		}
		if idx < 0 {
			if pinName := cmp.Or(n.cfgSelfName, n.pinnedSelf); pinName != "" {
				for i, e := range remotes {
					if e.Name == pinName {
						idx = i
						break
					}
				}
			}
		}
		if idx >= 0 {
			self = remotes[idx]
			remotes = append(remotes[:idx], remotes[idx+1:]...)
		} else if n.pinnedSelf != "" {
			n.pinnedSelf = ""
			_ = os.Remove(selfPath(n.stateDir))
		}
	}

	sortPeers(remotes)
	byIP := make(map[netip.Addr]int, len(remotes))
	peerOS := make(map[string]string, len(remotes))
	for i, e := range remotes {
		byIP[e.IP] = i
		if osName := cur.peerOS[e.Name]; osName != "" {
			peerOS[e.Name] = osName
		}
	}
	next := &peerSnapshot{
		hostPrefixes: hostPrefixes,
		self:         self,
		peers:        remotes,
		byIP:         byIP,
		peerOS:       peerOS,
	}
	n.snap.Store(next)
	return next, nil
}

func boundLocalIP(listenAddr string, fallback netip.Addr) netip.Addr {
	if bound, _, _, err := parseHostIP(listenAddr); err == nil && bound.IsValid() && !bound.IsUnspecified() {
		return bound
	}
	return fallback
}

func (n *Node) Logf() Logf { return n.logf }

func (n *Node) SelfName() string {
	s := n.snap.Load()
	return SelfHostName(Net{
		Self:  Peer{Name: cmp.Or(n.cfgSelfName, s.self.Name)},
		Peers: s.peers,
	})
}

func (n *Node) ListenAddr() string {
	n.mu.Lock()
	ln := n.peerLn
	addr := n.listenAddr
	n.mu.Unlock()
	if ln != nil {
		return ln.Addr().String()
	}
	return addr
}

func (n *Node) resolveListen() (addr string, localIP netip.Addr, err error) {
	s, rerr := n.reloadPeers(true)
	if n.cfgListen != "" {
		return n.cfgListen, deriveLocalIP(n.cfgListen, s.hostPrefixes, s.self), nil
	}
	if rerr != nil {
		return "", netip.Addr{}, rerr
	}
	if !s.self.Valid() || !hasHostIP(s.hostPrefixes, s.self.IP) {
		return "", netip.Addr{}, fmt.Errorf("%w in %s (add this host or pass -l)", errNoSelfMatch, PeersPath(n.stateDir))
	}
	if !s.self.Dialable() {
		return "", s.self.IP, nil
	}
	return s.self.Addr, s.self.IP, nil
}

func (n *Node) preparePeerListen() error {
	n.mu.Lock()
	switch n.state {
	case nodeClosed:
		n.mu.Unlock()
		return net.ErrClosed
	case nodeListening, nodeServing:
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()
	return n.syncPeerListener()
}

func (n *Node) ListenPeer() (string, error) {
	if err := n.preparePeerListen(); err != nil {
		return "", err
	}
	return n.ListenAddr(), nil
}

func closeListener(ln net.Listener, cancel context.CancelFunc) {
	if cancel != nil {
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

// takeListenerLocked detaches the peer listener; the caller closes the
// returned values after releasing mu.
func (n *Node) takeListenerLocked(resetListenAddr bool) (net.Listener, context.CancelFunc) {
	ln, cancel := n.peerLn, n.peerCancel
	n.peerLn, n.peerCancel, n.bindAddr = nil, nil, ""
	n.localIP = netip.Addr{}
	n.listenAddr = ""
	if resetListenAddr {
		n.listenAddr = n.cfgListen
	}
	return ln, cancel
}

func (n *Node) startPeerLoopLocked(ln net.Listener) {
	if ln == nil || n.srvCtx == nil || n.peerHandler == nil {
		return
	}
	pctx, pcancel := context.WithCancel(n.srvCtx)
	n.peerCancel = pcancel
	handler := n.peerHandler
	allowLn := &allowListener{
		Listener: ln,
		logf:     n.logf,
		allow: func(a net.Addr) bool {
			if a == nil {
				return false
			}
			_, ok := n.lookupPeerCaller(a.String())
			return ok
		},
	}
	n.peerWG.Add(1)
	go func() {
		defer n.peerWG.Done()
		defer pcancel()
		err := ServeListener(pctx, allowLn, handler, defaultReadHeaderTimeout)
		n.mu.Lock()
		if n.peerLn == ln {
			n.takeListenerLocked(false)
		}
		n.mu.Unlock()
		if err != nil && pctx.Err() == nil {
			n.logf("yo: peer server: %v", err)
		}
	}()
}

func (n *Node) dropDeferredListener(err error) bool {
	var oldLn net.Listener
	var oldCancel context.CancelFunc
	n.mu.Lock()
	if n.state == nodeClosed {
		n.mu.Unlock()
		return true
	}
	if IsDeferredListenErr(err) {
		oldLn, oldCancel = n.takeListenerLocked(false)
	}
	n.mu.Unlock()
	closeListener(oldLn, oldCancel)
	return false
}

func (n *Node) syncPeerListener() error {
	n.syncMu.Lock()
	defer n.syncMu.Unlock()

	n.mu.Lock()
	closed := n.state == nodeClosed
	n.mu.Unlock()
	if closed {
		return net.ErrClosed
	}

	wantAddr, lip, err := n.resolveListen()
	if err != nil {
		if n.dropDeferredListener(err) {
			return net.ErrClosed
		}
		return err
	}

	n.mu.Lock()
	if n.state == nodeClosed {
		n.mu.Unlock()
		return net.ErrClosed
	}
	alreadySynced := n.state != nodeIdle && wantAddr == n.bindAddr && ((wantAddr == "" && n.peerLn == nil) || (wantAddr != "" && n.peerLn != nil))
	if alreadySynced {
		if n.peerLn != nil {
			n.localIP = boundLocalIP(n.listenAddr, lip)
		} else {
			n.localIP = lip
		}
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()

	var newLn net.Listener
	if wantAddr != "" {
		lc := net.ListenConfig{
			KeepAliveConfig: peerKeepAlive,
			Control:         sys.TunePeerTCPControl,
		}
		newLn, err = lc.Listen(context.Background(), "tcp", wantAddr)
		if err != nil {
			if n.dropDeferredListener(err) {
				return net.ErrClosed
			}
			return err
		}
	}

	n.mu.Lock()
	if n.state == nodeClosed {
		n.mu.Unlock()
		if newLn != nil {
			_ = newLn.Close()
		}
		return net.ErrClosed
	}
	oldLn, oldCancel := n.peerLn, n.peerCancel
	n.peerLn = newLn
	n.peerCancel = nil
	n.bindAddr = wantAddr
	if newLn != nil {
		n.listenAddr = newLn.Addr().String()
		n.localIP = boundLocalIP(n.listenAddr, lip)
	} else {
		n.listenAddr = ""
		n.localIP = lip
	}
	if n.state == nodeServing && newLn != nil {
		n.startPeerLoopLocked(newLn)
	} else if n.state == nodeIdle {
		n.state = nodeListening
	}
	n.mu.Unlock()

	closeListener(oldLn, oldCancel)
	return nil
}

func (n *Node) ServePeerSync(onSync func()) HandlerFunc {
	return func(_ Peer, w *Responder, _ *Request) {
		err := n.syncPeerListener()
		if onSync != nil {
			onSync()
		}
		if err == nil {
			err = n.snap.Load().peersErr
		}
		if err != nil && !IsDeferredListenErr(err) && !errors.Is(err, net.ErrClosed) {
			n.logf("yo: sync peer listener: %v", err)
			w.Error(StatusBadRequest, err.Error())
			return
		}
		w.OK(0, nil, nil)
	}
}

func (n *Node) OnRouteChange() {
	if err := n.syncPeerListener(); err != nil && !IsDeferredListenErr(err) && !errors.Is(err, net.ErrClosed) {
		n.logf("yo: sync peer listener: %v", err)
	}
}

func (n *Node) lookupPeerCaller(remoteAddr string) (Peer, bool) {
	ip, _, _, err := parseHostIP(remoteAddr)
	if err != nil || !ip.IsValid() {
		return Peer{}, false
	}
	s := n.snap.Load()
	idx, ok := s.byIP[ip]
	if !ok {
		return Peer{}, false
	}
	p := s.peers[idx]
	p.OS = s.peerOS[p.Name]
	return p, true
}

type allowListener struct {
	net.Listener
	allow func(net.Addr) bool
	logf  Logf
}

func (l *allowListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.allow(c.RemoteAddr()) {
			return c, nil
		}
		addr := c.RemoteAddr()
		_ = c.Close()
		if addr != nil {
			if ip, _, _, perr := parseHostIP(addr.String()); perr == nil && ip.IsValid() {
				l.logf("yo: reject unlisted peer %s", ip)
			}
		}
	}
}

func (n *Node) selfPeer(name string, ip netip.Addr, peerAddr string, macs []string) Peer {
	return Peer{
		Name: name,
		IP:   ip,
		Addr: cmp.Or(n.ListenAddr(), peerAddr),
		OS:   runtime.GOOS,
		MACs: macs,
	}
}

func (n *Node) netFromSnap(s *peerSnapshot) Net {
	var peers []Peer
	if len(s.peers) > 0 {
		peers = make([]Peer, len(s.peers))
		for i, p := range s.peers {
			p.OS = s.peerOS[p.Name]
			peers[i] = p
		}
	}
	return Net{
		Self:  n.selfPeer(cmp.Or(n.cfgSelfName, s.self.Name), s.self.IP, s.self.Addr, s.self.MACs),
		Peers: peers,
	}
}

func (n *Node) Net() Net {
	return n.netFromSnap(n.snap.Load())
}

func (n *Node) PeerOS(name string) (string, bool) {
	q := strings.ToLower(strings.TrimSpace(name))
	if q == "" {
		return "", false
	}
	s := n.snap.Load()
	selfName := cmp.Or(n.cfgSelfName, s.self.Name)
	if q == "self" || (selfName != "" && q == selfName) {
		return runtime.GOOS, true
	}
	osName := s.peerOS[q]
	return osName, osName != ""
}

func (n *Node) RecordPeerOS(name, osName string) {
	q := strings.ToLower(strings.TrimSpace(name))
	osName = strings.ToLower(strings.TrimSpace(osName))
	if q == "" || osName == "" {
		return
	}
	cur := n.snap.Load()
	if cur.peerOS[q] == osName || !hasPeerName(cur.peers, q) {
		return
	}
	n.peersMu.Lock()
	defer n.peersMu.Unlock()
	cur = n.snap.Load()
	if cur.peerOS[q] == osName || !hasPeerName(cur.peers, q) {
		return
	}
	nextOS := maps.Clone(cur.peerOS)
	if nextOS == nil {
		nextOS = make(map[string]string, 1)
	}
	nextOS[q] = osName
	cp := *cur
	cp.peerOS = nextOS
	n.snap.Store(&cp)
}

func (n *Node) DialPeer(ctx context.Context, _ string, addr string) (net.Conn, error) {
	ip, port, norm, err := parsePeerAddr(addr)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("invalid peer address %q", addr)
	}
	if n.dial != nil {
		return n.dial(ctx, "tcp", norm)
	}
	d := net.Dialer{
		KeepAliveConfig: peerKeepAlive,
		Control:         sys.TunePeerTCPControl,
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		d.Timeout = 10 * time.Second
	}
	n.mu.Lock()
	lip := n.localIP
	n.mu.Unlock()
	snap := n.snap.Load()
	if lip.IsValid() && !ip.IsLoopback() && sys.IPMatchesPrefix(lip, ip, snap.hostPrefixes) {
		d.LocalAddr = &net.TCPAddr{IP: lip.AsSlice(), Zone: lip.Zone()}
	}
	return d.DialContext(ctx, "tcp", norm)
}

func (n *Node) Serve(ctx context.Context, localLn net.Listener, h HandlerFunc, onReady func()) error {
	if localLn != nil {
		defer localLn.Close()
	}

	if err := n.preparePeerListen(); err != nil {
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if !IsDeferredListenErr(err) {
			return fmt.Errorf("listen peer: %w", err)
		}
	}

	peerHandler := func(w *Responder, r *Request) {
		if h == nil {
			w.Error(StatusBadRequest, "unsupported op")
			return
		}
		caller, ok := n.lookupPeerCaller(r.RemoteAddr)
		if !ok {
			w.Error(StatusForbidden, "unknown peer")
			return
		}
		h(caller, w, r)
	}

	srvCtx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	switch n.state {
	case nodeClosed:
		n.mu.Unlock()
		cancel()
		return nil
	case nodeServing:
		n.mu.Unlock()
		cancel()
		return errors.New("yo: node already serving")
	}
	n.state = nodeServing
	n.srvCtx = srvCtx
	n.srvCancel = cancel
	n.peerHandler = peerHandler
	if n.peerLn != nil {
		n.startPeerLoopLocked(n.peerLn)
	}
	n.mu.Unlock()

	defer func() {
		cancel()
		n.syncMu.Lock()
		n.mu.Lock()
		activeLn, activeCancel := n.takeListenerLocked(true)
		n.srvCtx = nil
		n.srvCancel = nil
		n.peerHandler = nil
		if n.state == nodeServing {
			n.state = nodeIdle
		}
		n.mu.Unlock()
		n.syncMu.Unlock()
		closeListener(activeLn, activeCancel)
		n.peerWG.Wait()
	}()

	if onReady != nil {
		onReady()
	}

	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	if localLn != nil {
		localHandler := func(w *Responder, r *Request) {
			if h == nil {
				w.Error(StatusBadRequest, "unsupported op")
				return
			}
			h(Peer{Name: n.SelfName(), Local: true}, w, r)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := ServeListener(srvCtx, localLn, localHandler, defaultReadHeaderTimeout)
			n.mu.Lock()
			closed := n.state == nodeClosed
			n.mu.Unlock()
			if err != nil && !closed {
				errCh <- fmt.Errorf("local server: %w", err)
			}
			cancel()
		}()
	}

	<-srvCtx.Done()
	wg.Wait()

	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func (n *Node) Close() {
	n.mu.Lock()
	if n.state == nodeClosed {
		n.mu.Unlock()
		return
	}
	n.state = nodeClosed
	peerLn, peerCancel := n.takeListenerLocked(true)
	srvCancel := n.srvCancel
	n.srvCancel = nil
	n.mu.Unlock()
	if srvCancel != nil {
		srvCancel()
	}
	closeListener(peerLn, peerCancel)
}
