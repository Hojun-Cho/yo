package peer

import (
	"cmp"
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const defaultStreamOpenTimeout = 20 * time.Second

type StreamHead struct {
	Peer   string
	PeerOS string
	Self   string
	Extra  []byte
}

func PackStreamMeta(peerName, peerOS string, extra ...[]byte) []byte {
	extLen := 0
	for _, e := range extra {
		extLen += len(e)
	}
	buf := make([]byte, 0, len(peerName)+len(peerOS)+extLen+4)
	buf = AppendMeta(buf, peerName)
	buf = AppendMeta(buf, peerOS)
	for _, e := range extra {
		buf = append(buf, e...)
	}
	return buf
}

func unpackStreamMeta(meta []byte) (peerName, peerOS string, extra []byte) {
	var ok bool
	peerName, meta, ok = ReadMeta(meta)
	if !ok {
		return "", "", nil
	}
	peerOS, meta, ok = ReadMeta(meta)
	if !ok {
		return peerName, "", nil
	}
	if len(meta) == 0 {
		return peerName, peerOS, nil
	}
	return peerName, peerOS, meta
}

func hasCloseWrite(c net.Conn) bool {
	_, ok := c.(interface{ CloseWrite() error })
	return ok
}

func SetNoDelay(c net.Conn) {
	if tc, ok := c.(interface{ SetNoDelay(bool) error }); ok {
		_ = tc.SetNoDelay(true)
	}
}

const spliceIdleDrain = 2 * time.Second

func SpliceHalfClose(a, b net.Conn) {
	halfClose := hasCloseWrite(a) && hasCloseWrite(b)
	var (
		dlMu    sync.Mutex
		peerEOF bool
	)
	armDrain := func(c ...net.Conn) {
		dlMu.Lock()
		peerEOF = true
		dl := time.Now().Add(spliceIdleDrain)
		for _, conn := range c {
			_ = conn.SetDeadline(dl)
		}
		dlMu.Unlock()
	}
	bumpDrain := func(dst, src net.Conn, writeOnly bool) {
		dlMu.Lock()
		if peerEOF {
			dl := time.Now().Add(spliceIdleDrain)
			if !writeOnly {
				_ = src.SetReadDeadline(dl)
			}
			_ = dst.SetWriteDeadline(dl)
		}
		dlMu.Unlock()
	}
	copyDir := func(dst, src net.Conn) error {
		if halfClose {
			_, err := io.Copy(dst, src)
			return err
		}
		buf := make([]byte, 32<<10)
		for {
			bumpDrain(dst, src, false)
			n, rerr := src.Read(buf)
			if n > 0 {
				bumpDrain(dst, src, true)
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return werr
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					return nil
				}
				return rerr
			}
		}
	}
	pipe := func(dst, src net.Conn) {
		if err := copyDir(dst, src); err != nil {
			now := time.Now()
			_ = dst.SetDeadline(now)
			_ = src.SetDeadline(now)
			return
		}
		sentFIN := sys.CloseWrite(dst)
		if !sentFIN || !halfClose {
			armDrain(dst, src)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pipe(b, a)
	}()
	pipe(a, b)
	<-done
	_ = a.Close()
	_ = b.Close()
}

type proxyCloser struct {
	mu     sync.Mutex
	closed bool
	cancel context.CancelFunc
	conns  [2]io.Closer
	n      int
}

func (p *proxyCloser) add(c io.Closer) bool {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = c.Close()
		return false
	}
	p.conns[p.n] = c
	p.n++
	p.mu.Unlock()
	return true
}

func (p *proxyCloser) isClosed() bool {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	return closed
}

func (p *proxyCloser) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	cancel, conns, n := p.cancel, p.conns, p.n
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range conns[:n] {
		_ = c.Close()
	}
	return nil
}

func ProxyPeerStream(
	w *Responder,
	r *Request,
	dialPeer func(context.Context, string, string) (net.Conn, error),
	gate *StreamGate,
	addr string,
	op Op,
	flags uint8,
	meta, body []byte,
	peerName string,
) {
	if r.Flags&FlagStream == 0 {
		w.Error(StatusBadRequest, "stream flag required")
		return
	}
	dctx, cancel := context.WithTimeout(r.Context(), defaultStreamOpenTimeout)
	defer cancel()

	pc := &proxyCloser{cancel: cancel}
	if gate != nil {
		peerIP, _, _, _ := parseHostIP(addr)
		untrack, ok := gate.TrackPeer(pc, peerIP)
		if !ok {
			w.Error(StatusUnavailable, "node is paused")
			return
		}
		defer untrack()
	}

	peerConn, head, err := OpenStream(dctx, dialPeer, "tcp", addr, op, flags, meta, body, defaultStreamOpenTimeout)
	cancel()
	if err != nil {
		if pc.isClosed() {
			w.Error(StatusUnavailable, "node is paused")
			return
		}
		w.Error(proxyErrStatus(err), err.Error())
		return
	}
	if !pc.add(peerConn) {
		w.Error(StatusUnavailable, "node is paused")
		return
	}

	rmeta := PackStreamMeta(cmp.Or(peerName, head.Peer), head.PeerOS, head.Extra)
	localConn, err := w.AcceptStream(rmeta)
	if err != nil {
		_ = peerConn.Close()
		return
	}
	if !pc.add(localConn) {
		return
	}
	SpliceHalfClose(localConn, peerConn)
}

type gateState uint8

const (
	gateOpen gateState = iota
	gatePaused
	gateClosed
)

// StreamGate tracks live peer streams and pauses or revokes them on sleep and peer removal.
type StreamGate struct {
	mu          sync.Mutex
	state       gateState
	closeCtx    context.Context
	closeCancel context.CancelFunc
	changeCh    chan struct{}
	allowPeer   func(netip.Addr) bool
	streams     map[io.Closer]netip.Addr
}

func (g *StreamGate) setPeerAllow(fn func(netip.Addr) bool) {
	g.mu.Lock()
	g.allowPeer = fn
	g.mu.Unlock()
}

func (g *StreamGate) Paused() bool {
	g.mu.Lock()
	paused := g.state != gateOpen
	g.mu.Unlock()
	return paused
}

func (g *StreamGate) Closed() bool {
	g.mu.Lock()
	closed := g.state == gateClosed
	g.mu.Unlock()
	return closed
}

func (g *StreamGate) notifyChangeLocked() {
	if g.changeCh != nil {
		close(g.changeCh)
		g.changeCh = nil
	}
}

func (g *StreamGate) waitOpen(ctx context.Context) bool {
	for {
		g.mu.Lock()
		if g.state == gateOpen {
			g.mu.Unlock()
			return true
		}
		if g.state == gateClosed {
			g.mu.Unlock()
			return false
		}
		if g.changeCh == nil {
			g.changeCh = make(chan struct{})
		}
		ch := g.changeCh
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

func (g *StreamGate) Track(c io.Closer) (func(), bool) {
	return g.TrackPeer(c, netip.Addr{})
}

func (g *StreamGate) TrackPeer(c io.Closer, ip netip.Addr) (func(), bool) {
	if ip.IsValid() {
		ip = ip.Unmap()
	}
	g.mu.Lock()
	if g.state != gateOpen || (ip.IsValid() && g.allowPeer != nil && !g.allowPeer(ip)) {
		g.mu.Unlock()
		_ = c.Close()
		return func() {}, false
	}
	if g.streams == nil {
		g.streams = make(map[io.Closer]netip.Addr)
	}
	g.streams[c] = ip
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(g.streams, c)
		g.mu.Unlock()
	}, true
}

func (g *StreamGate) revokeUnlisted() {
	g.mu.Lock()
	allow := g.allowPeer
	if allow == nil {
		g.mu.Unlock()
		return
	}
	var revoked []io.Closer
	for c, ip := range g.streams {
		if ip.IsValid() && !allow(ip) {
			delete(g.streams, c)
			revoked = append(revoked, c)
		}
	}
	g.mu.Unlock()
	for _, c := range revoked {
		_ = c.Close()
	}
}

func (g *StreamGate) CloseContext() context.Context {
	g.mu.Lock()
	if g.closeCtx == nil {
		g.closeCtx, g.closeCancel = context.WithCancel(context.Background())
		if g.state == gateClosed {
			g.closeCancel()
		}
	}
	ctx := g.closeCtx
	g.mu.Unlock()
	return ctx
}

func (g *StreamGate) drainLocked() []io.Closer {
	if len(g.streams) == 0 {
		g.streams = nil
		return nil
	}
	active := make([]io.Closer, 0, len(g.streams))
	for c := range g.streams {
		active = append(active, c)
	}
	g.streams = nil
	return active
}

func (g *StreamGate) SetPaused(paused bool) bool {
	g.mu.Lock()
	if g.state == gateClosed {
		g.mu.Unlock()
		return false
	}
	want := gateOpen
	if paused {
		want = gatePaused
	}
	if g.state == want {
		g.mu.Unlock()
		return false
	}
	g.state = want
	var active []io.Closer
	if paused {
		active = g.drainLocked()
	}
	g.notifyChangeLocked()
	g.mu.Unlock()
	for _, c := range active {
		_ = c.Close()
	}
	return true
}

func (g *StreamGate) Close() {
	g.mu.Lock()
	if g.state == gateClosed {
		g.mu.Unlock()
		return
	}
	g.state = gateClosed
	cancel := g.closeCancel
	active := g.drainLocked()
	g.notifyChangeLocked()
	g.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range active {
		_ = c.Close()
	}
}
