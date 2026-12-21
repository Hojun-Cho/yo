package fs

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	fsDialTimeout     = 5 * time.Second
	fsHeaderTimeout   = 30 * time.Second
	fsDialBackoffInit = time.Second
	fsDialBackoffMax  = 10 * time.Second
)

type fsOpInfo struct {
	idempotent bool
	timeout    time.Duration
}

var fsOps = [...]fsOpInfo{
	fsOpStat:     {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpReadDir:  {idempotent: true, timeout: fsIOTimeout},
	fsOpReadlink: {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpRead:     {idempotent: true, timeout: fsIOTimeout},
	fsOpWrite:    {idempotent: true, timeout: fsIOTimeout},
	fsOpCreate:   {timeout: fsIOTimeout},
	fsOpMkdir:    {timeout: fsIOTimeout},
	fsOpSymlink:  {timeout: fsIOTimeout},
	fsOpRemove:   {timeout: fsIOTimeout},
	fsOpRename:   {timeout: fsIOTimeout},
	fsOpSetAttr:  {idempotent: true, timeout: fsIOTimeout},
	fsOpFsync:    {idempotent: true, timeout: fsIOTimeout},
	fsOpStatFS:   {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpRealpath: {idempotent: true, timeout: fsMetaTimeout / 2},
}

type dialFail struct {
	until   time.Time
	backoff time.Duration
	err     error
}

type mountHooks struct {
	ClearDirCache func()
	InvalidateDir func(peerName, dir string)
	MountRoot     func() (string, bool)
}

// Tree serves local filesystem streams (OpFS, OpCP) and pools interactive
// client connections to peer filesystems.
type Tree struct {
	b        *peer.Node
	logf     peer.Logf
	homeDir  string
	homeWire string

	gate        *peer.StreamGate
	closeCtx    context.Context
	cancelClose context.CancelFunc
	inbound     atomic.Int32
	mount       atomic.Pointer[mountHooks]
	pseudoDevs  pseudoDevCache

	mu          sync.RWMutex
	pool        map[string]*fsPeerConn
	inboundIdle map[*idleTracker]func()
	dialing     map[string]*dialWait
	dialBackoff map[string]dialFail
	dialWG      sync.WaitGroup

	closeOnce sync.Once
}

func homeWireFor(homeDir string) string {
	if homeDir == "" || !filepath.IsAbs(homeDir) {
		return ""
	}
	clean := filepath.Clean(homeDir)
	if runtime.GOOS != "windows" && wirepath.IsHiddenExportPath(filepath.ToSlash(clean)) {
		return ""
	}
	wire, ok := wirepath.OSPathToWire(clean)
	if !ok || len(wire) > maxFSPath {
		return ""
	}
	if _, isHome := wirepath.CutNetNHome(wire); isHome {
		return ""
	}
	return wire
}

func parsePeerHomeExtra(extra []byte) string {
	if len(extra) == 0 {
		return ""
	}
	p, rest, ok := peer.ReadMeta(extra)
	if !ok || len(rest) != 0 || !strings.HasPrefix(p, "/") || strings.IndexByte(p, 0) >= 0 || len(p) > maxFSPath {
		return ""
	}
	clean := path.Clean(p)
	if _, isHome := wirepath.CutNetNHome(clean); isHome {
		return ""
	}
	if wirepath.IsNetNPath(clean) {
		return ""
	}
	return clean
}

// NewTree constructs a filesystem Tree bound to b and gate.
func NewTree(b *peer.Node, gate *peer.StreamGate, logf peer.Logf) *Tree {
	closeCtx, cancelClose := context.WithCancel(gate.CloseContext())
	homeDir := sys.UserHomeDir()
	return &Tree{
		b:           b,
		logf:        logf,
		homeDir:     homeDir,
		homeWire:    homeWireFor(homeDir),
		gate:        gate,
		closeCtx:    closeCtx,
		cancelClose: cancelClose,
	}
}

func (ft *Tree) isPaused() bool { return !ft.isClosed() && ft.gate.Paused() }
func (ft *Tree) isClosed() bool { return ft.closeCtx.Err() != nil }

func (ft *Tree) takePoolConnsLocked() []*fsPeerConn {
	conns := make([]*fsPeerConn, 0, len(ft.pool))
	for _, c := range ft.pool {
		conns = append(conns, c)
	}
	clear(ft.pool)
	return conns
}

func dialBackoffExpired(now time.Time, bf dialFail) bool {
	return now.After(bf.until.Add(fsDialBackoffMax))
}

func (ft *Tree) pruneDialBackoffLocked(now time.Time) {
	for k, bf := range ft.dialBackoff {
		if dialBackoffExpired(now, bf) {
			delete(ft.dialBackoff, k)
		}
	}
}

func (ft *Tree) acquireInboundSlot() (func(), bool) {
	if ft.isClosed() || ft.isPaused() {
		return func() {}, false
	}
	evicted := false
	for {
		cur := ft.inbound.Load()
		if ft.isClosed() || ft.isPaused() {
			return func() {}, false
		}
		if cur >= maxInboundFSStreams {
			if evicted {
				return func() {}, false
			}
			evicted = true
			ft.closeIdleInbound(1)
			continue
		}
		if ft.inbound.CompareAndSwap(cur, cur+1) {
			return sync.OnceFunc(func() { ft.inbound.Add(-1) }), true
		}
	}
}

func (ft *Tree) registerInboundIdle(release func()) func(*idleTracker) func() {
	return func(it *idleTracker) func() {
		ft.mu.Lock()
		if ft.inboundIdle == nil {
			ft.inboundIdle = make(map[*idleTracker]func())
		}
		ft.inboundIdle[it] = release
		ft.mu.Unlock()
		return func() {
			ft.mu.Lock()
			delete(ft.inboundIdle, it)
			ft.mu.Unlock()
		}
	}
}

func (ft *Tree) closeIdleInbound(limit int) {
	ft.mu.Lock()
	var closers []func()
	for it, release := range ft.inboundIdle {
		if it.tryClose() {
			delete(ft.inboundIdle, it)
			if release != nil {
				release()
			}
			closers = append(closers, it.onClose)
			if limit > 0 && len(closers) >= limit {
				break
			}
		}
	}
	ft.mu.Unlock()
	for _, fn := range closers {
		fn()
	}
}

func (ft *Tree) OnPowerChange(paused bool) {
	ft.mu.Lock()
	if ft.isClosed() {
		ft.mu.Unlock()
		return
	}
	var conns []*fsPeerConn
	if paused {
		conns = ft.takePoolConnsLocked()
	} else {
		clear(ft.dialBackoff)
	}
	ft.mu.Unlock()

	for _, c := range conns {
		c.fail(errPaused, false)
	}
	if paused {
		if h := ft.mount.Load(); h != nil && h.ClearDirCache != nil {
			h.ClearDirCache()
		}
	}
}

func (ft *Tree) OnRouteChange() {
	nm := ft.b.Net()
	ft.mu.Lock()
	if ft.isClosed() {
		ft.mu.Unlock()
		return
	}
	clear(ft.dialBackoff)
	var idleConns, revokedConns []*fsPeerConn
	for k, c := range ft.pool {
		if !peer.IsSelfQuery(nm, k) {
			if _, err := peer.ResolvePeerNode(nm, k); err != nil {
				delete(ft.pool, k)
				revokedConns = append(revokedConns, c)
				continue
			}
		}
		if c.tryCloseIdle() {
			delete(ft.pool, k)
			idleConns = append(idleConns, c)
		}
	}
	ft.mu.Unlock()

	for _, c := range revokedConns {
		c.fail(errPeerDown, false)
	}
	for _, c := range idleConns {
		_ = c.conn.Close()
	}
}

func (ft *Tree) invalidateDir(peerName, dir string) {
	if h := ft.mount.Load(); h != nil && h.InvalidateDir != nil {
		h.InvalidateDir(peerName, dir)
	}
}

func (ft *Tree) Close() {
	ft.closeOnce.Do(func() {
		ft.mu.Lock()
		ft.cancelClose()
		clear(ft.dialBackoff)
		conns := ft.takePoolConnsLocked()
		ft.mu.Unlock()

		for _, c := range conns {
			c.fail(errFSClosed, false)
		}
		ft.dialWG.Wait()
	})
}

func (ft *Tree) MountRoot() (string, bool) {
	if h := ft.mount.Load(); h != nil && h.MountRoot != nil {
		return h.MountRoot()
	}
	return "", false
}

func (ft *Tree) RegisterHandlers(rt *peer.Router) {
	rt.Handle(peer.OpFS, peer.RoutePeer, peer.FlagStream, ft.servePeer)
	rt.Handle(peer.OpCP, peer.RouteLocal|peer.RouteUnary, peer.FlagStream, ft.serveLocalCP)
}

func (ft *Tree) servePeer(caller peer.Peer, w *peer.Responder, _ *peer.Request) {
	if ft.isClosed() || ft.isPaused() {
		w.Error(peer.StatusUnavailable, "node is paused")
		return
	}
	releaseSlot, ok := ft.acquireInboundSlot()
	if !ok {
		w.Error(peer.StatusUnavailable, "filesystem busy or paused")
		return
	}
	defer releaseSlot()
	var extra []byte
	if ft.homeWire != "" {
		extra = peer.AppendMeta(nil, ft.homeWire)
	}
	hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS, extra))
	if err != nil {
		return
	}
	untrack, ok := ft.gate.TrackPeer(hc, caller.IP)
	if !ok {
		return
	}
	defer untrack()
	ft.serveFS(hc, releaseSlot)
}

func (ft *Tree) serveFS(conn net.Conn, releaseSlot func()) {
	defer conn.Close()
	t := &fsTarget{
		homeDir:       ft.homeDir,
		pseudoDevs:    &ft.pseudoDevs,
		createdWrites: &createdWriteCache{},
	}
	if err := serveStream(ft.closeCtx, conn, t, ft.registerInboundIdle(releaseSlot)); err != nil &&
		!errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !sys.IsPeerGoneErr(err) {
		ft.logf("yo fs: stream: %v", err)
	}
}

type fsPeerError struct{ err error }

func (e fsPeerError) Error() string { return e.err.Error() }
func (e fsPeerError) Unwrap() error { return e.err }

type fsPipeConn struct {
	r net.Conn
	w net.Conn
}

func pipe() (net.Conn, net.Conn) {
	r1, w1 := net.Pipe()
	r2, w2 := net.Pipe()
	return &fsPipeConn{r: r1, w: w2}, &fsPipeConn{r: r2, w: w1}
}

func (c *fsPipeConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *fsPipeConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *fsPipeConn) CloseWrite() error           { return c.w.Close() }
func (c *fsPipeConn) Close() error                { return errors.Join(c.r.Close(), c.w.Close()) }
func (c *fsPipeConn) LocalAddr() net.Addr         { return c.r.LocalAddr() }
func (c *fsPipeConn) RemoteAddr() net.Addr        { return c.r.RemoteAddr() }
func (c *fsPipeConn) SetDeadline(t time.Time) error {
	return errors.Join(c.r.SetReadDeadline(t), c.w.SetWriteDeadline(t))
}
func (c *fsPipeConn) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *fsPipeConn) SetWriteDeadline(t time.Time) error { return c.w.SetWriteDeadline(t) }

func (ft *Tree) canonicalPeer(peerName string) string {
	trimmed := strings.TrimSpace(peerName)
	nm := ft.b.Net()
	if peer.IsSelfQuery(nm, trimmed) {
		return peer.SelfHostName(nm)
	}
	if p, ok, err := peer.MatchPeer(nm, trimmed); err == nil && ok && p.Name != "" {
		return p.Name
	}
	return strings.ToLower(trimmed)
}

func (ft *Tree) dialPeer(ctx context.Context, peerName string) (net.Conn, netip.Addr, string, error) {
	peerName = strings.TrimSpace(peerName)
	nm := ft.b.Net()
	if peer.IsSelfQuery(nm, peerName) {
		local, remote := pipe()
		go ft.serveFS(remote, nil)
		return local, netip.Addr{}, ft.homeWire, nil
	}
	p, err := peer.ResolvePeerNode(nm, peerName)
	if err != nil {
		return nil, netip.Addr{}, "", fsPeerError{err}
	}
	dctx, cancel := context.WithTimeout(ctx, fsDialTimeout)
	defer cancel()
	conn, head, err := peer.OpenStream(dctx, ft.b.DialPeer, "tcp", p.Addr, peer.OpFS, 0, nil, nil, fsHeaderTimeout)
	if err != nil {
		return nil, netip.Addr{}, "", fmt.Errorf("%s: %w", peerName, err)
	}
	if head.PeerOS != "" {
		ft.b.RecordPeerOS(p.Name, head.PeerOS)
	}
	return conn, p.IP, parsePeerHomeExtra(head.Extra), nil
}

type fsReply struct {
	op        byte
	payload   []byte
	err       error
	retryable bool
	sent      bool
}

type pendingReq struct {
	ch      chan fsReply
	timeout time.Duration
	sent    bool
}

type fsPeerConn struct {
	ft       *Tree
	peerKey  string
	conn     net.Conn
	dw       *sys.DeadlineWriter
	untrack  func()
	verf     [8]byte
	homeWire string

	writeCh chan fsOutFrame
	done    chan struct{}

	mu      sync.Mutex
	closed  bool
	nextTag uint32
	baseAt  time.Time
	pending map[uint32]pendingReq
}

func newFSPeerConn(ft *Tree, peerKey string, conn net.Conn, untrack func(), homeWire string) *fsPeerConn {
	c := &fsPeerConn{
		ft:       ft,
		peerKey:  peerKey,
		conn:     conn,
		dw:       &sys.DeadlineWriter{W: conn, IODeadline: sys.IODeadline{Set: conn.SetWriteDeadline, Timeout: fsIOTimeout}},
		untrack:  untrack,
		homeWire: homeWire,
		writeCh:  make(chan fsOutFrame, fsMaxInFlight),
		done:     make(chan struct{}),
		pending:  make(map[uint32]pendingReq),
	}
	_, _ = rand.Read(c.verf[:])
	return c
}

func (c *fsPeerConn) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *fsPeerConn) start() {
	go c.readLoop()
	go c.writeLoop()
}

func (c *fsPeerConn) tryCloseIdle() bool {
	c.mu.Lock()
	if c.closed || len(c.pending) != 0 {
		c.mu.Unlock()
		return false
	}
	c.closed = true
	close(c.done)
	c.mu.Unlock()
	return true
}

func (c *fsPeerConn) syncReadDeadlineLocked() {
	if c.closed {
		return
	}
	if len(c.pending) == 0 {
		_ = c.conn.SetReadDeadline(time.Time{})
		return
	}
	var maxT time.Duration
	for _, p := range c.pending {
		if p.timeout > maxT {
			maxT = p.timeout
		}
	}
	_ = c.conn.SetReadDeadline(c.baseAt.Add(maxT))
}

func (c *fsPeerConn) fail(err error, notifyTree bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	pending := c.pending
	c.pending = nil
	close(c.done)
	c.mu.Unlock()

	_ = c.conn.Close()
	if len(pending) == 0 && !notifyTree {
		return
	}
	dropErr := err
	if notifyTree {
		dropErr = c.ft.detachConn(c, err)
	}
	for _, p := range pending {
		if p.ch != nil {
			p.ch <- fsReply{err: dropErr, retryable: true, sent: p.sent}
		}
	}
}

func (c *fsPeerConn) writeLoop() {
	bw := bufio.NewWriterSize(c.dw, 64<<10)
	skip := func(tag uint32, dl time.Time) bool {
		c.mu.Lock()
		p, ok := c.pending[tag]
		expired := !dl.IsZero() && !time.Now().Before(dl)
		if !ok || p.ch == nil || expired {
			if ok {
				delete(c.pending, tag)
				if p.ch != nil {
					p.ch <- fsReply{err: context.DeadlineExceeded}
				}
			}
			c.syncReadDeadlineLocked()
			c.mu.Unlock()
			return true
		}
		p.sent = true
		c.pending[tag] = p
		c.mu.Unlock()
		return false
	}
	for {
		select {
		case <-c.done:
			return
		case req, ok := <-c.writeCh:
			if !ok {
				return
			}
			written, err := writeFSBatch(bw, skip, req, c.writeCh, c.done)
			if err != nil {
				c.fail(err, true)
				return
			}
			if written > 0 && len(c.writeCh) == 0 {
				c.dw.Clear()
			}
		}
	}
}

func (ft *Tree) detachConn(c *fsPeerConn, cause error) error {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.isClosed() {
		return errFSClosed
	}
	if ft.pool[c.peerKey] == c {
		delete(ft.pool, c.peerKey)
	}
	if cause != nil {
		return fmt.Errorf("yo-fs stream to %s closed: %w", c.peerKey, cause)
	}
	return fmt.Errorf("yo-fs stream to %s closed", c.peerKey)
}

func (c *fsPeerConn) readLoop() {
	br := bufio.NewReaderSize(c.conn, 64<<10)
	var err error
	for {
		var r fsReply
		var tag uint32
		r.op, tag, r.payload, err = readFSFrame(br)
		if err != nil {
			break
		}
		c.mu.Lock()
		p, ok := c.pending[tag]
		delete(c.pending, tag)
		c.baseAt = time.Now()
		c.syncReadDeadlineLocked()
		if ok && p.ch != nil {
			p.ch <- r
		}
		c.mu.Unlock()
	}
	c.fail(err, true)
	if c.untrack != nil {
		c.untrack()
	}
}

type dialWait struct {
	done chan struct{}
	conn *fsPeerConn
	err  error
}

func (ft *Tree) installDialConnLocked(key string, w *dialWait, conn net.Conn, peerIP netip.Addr, homeWire string, dialErr error) (res *fsPeerConn, startConn *fsPeerConn, closeConn bool, err error) {
	err = dialErr
	defer func() {
		w.conn, w.err = res, err
		if ft.dialing[key] == w {
			delete(ft.dialing, key)
		}
		close(w.done)
	}()
	if err == nil {
		if ft.isClosed() {
			return nil, nil, true, errFSClosed
		}
		if ft.isPaused() {
			return nil, nil, true, errPaused
		}
		if cur := ft.pool[key]; cur != nil && !cur.isClosed() {
			return cur, nil, true, nil
		}
		untrack, tracked := ft.gate.TrackPeer(conn, peerIP)
		if !tracked {
			if ft.isClosed() {
				return nil, nil, false, errFSClosed
			}
			return nil, nil, false, errPaused
		}
		c := newFSPeerConn(ft, key, conn, untrack, homeWire)
		if ft.pool == nil {
			ft.pool = make(map[string]*fsPeerConn)
		}
		ft.pool[key] = c
		delete(ft.dialBackoff, key)
		return c, c, false, nil
	}
	if _, isPeerErr := errors.AsType[fsPeerError](err); !isPeerErr && !ft.isClosed() && !ft.isPaused() {
		now := time.Now()
		ft.pruneDialBackoffLocked(now)
		next := fsDialBackoffInit
		if prev, ok := ft.dialBackoff[key]; ok && prev.backoff > 0 && !dialBackoffExpired(now, prev) {
			next = min(prev.backoff*2, fsDialBackoffMax)
		}
		if ft.dialBackoff == nil {
			ft.dialBackoff = make(map[string]dialFail)
		}
		ft.dialBackoff[key] = dialFail{
			until:   now.Add(next),
			backoff: next,
			err:     err,
		}
	}
	return nil, nil, false, err
}

func (ft *Tree) peerConn(ctx context.Context, peerName string) (*fsPeerConn, error) {
	if ft.isClosed() {
		return nil, errFSClosed
	}
	if ft.isPaused() {
		return nil, errPaused
	}

	ft.mu.RLock()
	fastHit := ft.pool[peerName]
	ft.mu.RUnlock()
	if fastHit != nil && !fastHit.isClosed() {
		return fastHit, nil
	}

	key := ft.canonicalPeer(peerName)

	var (
		hit    *fsPeerConn
		wait   *dialWait
		retErr error
	)
	ft.mu.Lock()
	switch {
	case ft.isClosed():
		retErr = errFSClosed
	case ft.isPaused():
		retErr = errPaused
	default:
		if c := ft.pool[key]; c != nil && !c.isClosed() {
			hit = c
		} else if bf, ok := ft.dialBackoff[key]; ok {
			now := time.Now()
			if now.Before(bf.until) {
				retErr = bf.err
			} else if dialBackoffExpired(now, bf) {
				delete(ft.dialBackoff, key)
			}
		}
		if hit == nil && retErr == nil {
			if w := ft.dialing[key]; w != nil {
				wait = w
			} else if err := ctx.Err(); err != nil {
				retErr = err
			} else {
				wait = &dialWait{done: make(chan struct{})}
				if ft.dialing == nil {
					ft.dialing = make(map[string]*dialWait)
				}
				ft.dialing[key] = wait
				ft.dialWG.Add(1)
				go func() {
					defer ft.dialWG.Done()
					conn, peerIP, homeWire, derr := ft.dialPeer(ft.closeCtx, peerName)
					ft.mu.Lock()
					_, startConn, closeConn, _ := ft.installDialConnLocked(key, wait, conn, peerIP, homeWire, derr)
					ft.mu.Unlock()
					if closeConn {
						_ = conn.Close()
					}
					if startConn != nil {
						startConn.start()
					}
				}()
			}
		}
	}
	ft.mu.Unlock()

	if retErr != nil {
		return nil, retErr
	}
	if hit != nil {
		return hit, nil
	}
	select {
	case <-wait.done:
		if wait.err != nil {
			return nil, wait.err
		}
		return wait.conn, nil
	case <-ft.closeCtx.Done():
		return nil, errFSClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (ft *Tree) peerHome(ctx context.Context, peerName string) (string, error) {
	c, err := ft.peerConn(ctx, peerName)
	if err != nil {
		return "", err
	}
	return c.homeWire, nil
}

func (c *fsPeerConn) reserveTag(info fsOpInfo, ch chan fsReply) (uint32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, false
	}
	if len(c.pending) == 0 {
		c.baseAt = time.Now()
	}
	c.nextTag++
	tag := c.nextTag
	c.pending[tag] = pendingReq{ch: ch, timeout: info.timeout}
	c.syncReadDeadlineLocked()
	return tag, true
}

func (c *fsPeerConn) roundTrip(ctx context.Context, op byte, info fsOpInfo, tag uint32, ch chan fsReply, req fsMsg) (fsDec, [8]byte, bool, error) {
	verf := c.verf
	replied := false
	defer func() {
		c.mu.Lock()
		if c.pending != nil {
			if p, ok := c.pending[tag]; ok {
				if !p.sent || replied {
					delete(c.pending, tag)
					c.syncReadDeadlineLocked()
				} else {
					p.ch = nil
					c.pending[tag] = p
				}
			}
		}
		c.mu.Unlock()
	}()

	if err := ctx.Err(); err != nil {
		return fsDec{}, [8]byte{}, false, err
	}
	dl := time.Now().Add(fsHeaderTimeout)
	if cdl, ok := ctx.Deadline(); ok && cdl.Before(dl) {
		dl = cdl
	}
	wreq := fsOutFrame{op: op, tag: tag, payload: req, deadline: dl}
	finishReply := func(r fsReply) (fsDec, [8]byte, bool, error) {
		if r.err != nil {
			if !r.retryable {
				return fsDec{}, [8]byte{}, false, r.err
			}
			return fsDec{}, [8]byte{}, !r.sent || info.idempotent, r.err
		}
		if r.op == fsOpError {
			return fsDec{}, [8]byte{}, false, decodeFSError(r.payload)
		}
		if r.op != op {
			return fsDec{}, [8]byte{}, false, fmt.Errorf("yo-fs: reply op %d != req op %d", r.op, op)
		}
		return fsDec{b: r.payload}, verf, false, nil
	}
	onConnDone := func() (fsDec, [8]byte, bool, error) {
		select {
		case r := <-ch:
			return finishReply(r)
		default:
		}
		return fsDec{}, [8]byte{}, true, fmt.Errorf("yo-fs stream to %s closed", c.peerKey)
	}

	select {
	case <-c.done:
		return onConnDone()
	default:
	}
	select {
	case c.writeCh <- wreq:
	case <-c.done:
		return onConnDone()
	case <-ctx.Done():
		return fsDec{}, [8]byte{}, false, ctx.Err()
	}
	select {
	case r := <-ch:
		replied = true
		return finishReply(r)
	case <-ctx.Done():
		return fsDec{}, [8]byte{}, false, ctx.Err()
	}
}

func (ft *Tree) call(ctx context.Context, peerName string, op byte, req fsMsg) (fsDec, [8]byte, error) {
	d, verf, retryable, err := ft.callOnce(ctx, peerName, op, req)
	if err != nil && retryable && ctx.Err() == nil && !ft.isClosed() && !ft.isPaused() {
		d, verf, _, err = ft.callOnce(ctx, peerName, op, req)
	}
	return d, verf, err
}

func (ft *Tree) callOnce(ctx context.Context, peerName string, op byte, req fsMsg) (fsDec, [8]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return fsDec{}, [8]byte{}, false, err
	}
	info := fsOps[op]
	var c *fsPeerConn
	var tag uint32
	ch := make(chan fsReply, 1)
	for attempt := range 2 {
		var err error
		c, err = ft.peerConn(ctx, peerName)
		if err != nil {
			return fsDec{}, [8]byte{}, false, err
		}
		var ok bool
		if tag, ok = c.reserveTag(info, ch); ok {
			break
		}
		dropErr := ft.detachConn(c, nil)
		if attempt == 1 {
			return fsDec{}, [8]byte{}, false, dropErr
		}
	}
	return c.roundTrip(ctx, op, info, tag, ch, req)
}

func checkFSPaths(ps ...string) error {
	for _, p := range ps {
		if len(p) > maxFSPath {
			return fsErrf(fsErrNameTooLong, "path exceeds %d bytes", maxFSPath)
		}
	}
	return nil
}

type fsDirEntry struct {
	name string
	attr fsAttr
}

func (ft *Tree) fsReadDir(ctx context.Context, peerName, p string) ([]fsDirEntry, error) {
	if err := checkFSPaths(p); err != nil {
		return nil, err
	}
	var out []fsDirEntry
	var after string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		d, _, err := ft.call(ctx, peerName, fsOpReadDir, newFSMsg().str(p).str(after))
		if err != nil {
			return nil, err
		}
		n := d.u32()
		if d.err != nil || uint64(n) > uint64(len(d.b))/(2+fsAttrLen) || uint64(len(out))+uint64(n) > maxFSReadDirEntries {
			return nil, fsErrf(fsErrInval, "malformed readdir reply")
		}
		for range n {
			name := d.str()
			attr := d.attr()
			if d.err != nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") || name <= after {
				return nil, fsErrf(fsErrInval, "malformed readdir reply")
			}
			after = name
			out = append(out, fsDirEntry{name: name, attr: attr})
		}
		more := d.u8()
		if d.err != nil || len(d.b) != 0 || more > 1 {
			return nil, fsErrf(fsErrInval, "malformed readdir reply")
		}
		if more == 0 {
			return out, nil
		}
		if n == 0 {
			return nil, fsErrf(fsErrInval, "malformed readdir reply")
		}
	}
}

func (ft *Tree) fsReadlink(ctx context.Context, peerName, p string) (string, error) {
	if err := checkFSPaths(p); err != nil {
		return "", err
	}
	d, _, err := ft.call(ctx, peerName, fsOpReadlink, newFSMsg().str(p))
	if err != nil {
		return "", err
	}
	target := d.str()
	if d.err != nil || len(d.b) != 0 {
		return "", fsErrf(fsErrInval, "malformed reply")
	}
	return target, nil
}

func (ft *Tree) fsRealpath(ctx context.Context, peerName, p string) (resolved string, a fsAttr, exists bool, err error) {
	if err := checkFSPaths(p); err != nil {
		return "", fsAttr{}, false, err
	}
	d, _, err := ft.call(ctx, peerName, fsOpRealpath, newFSMsg().str(p))
	if err != nil {
		return "", fsAttr{}, false, err
	}
	ex := d.u8()
	resolved = d.str()
	if ex == 1 {
		a = d.attr()
	}
	if d.err != nil || len(d.b) != 0 || ex > 1 || resolved == "" {
		return "", fsAttr{}, false, fsErrf(fsErrInval, "malformed reply")
	}
	return resolved, a, ex == 1, nil
}

func (ft *Tree) fsCreate(ctx context.Context, peerName, p string, mode uint32, flags uint8) (fsAttr, error) {
	if err := checkFSPaths(p); err != nil {
		return fsAttr{}, err
	}
	return ft.fsAttrCall(ctx, peerName, fsOpCreate, newFSMsg().str(p).u32(mode).u8(flags))
}

func (ft *Tree) fsMkdir(ctx context.Context, peerName, p string, mode uint32) (fsAttr, error) {
	if err := checkFSPaths(p); err != nil {
		return fsAttr{}, err
	}
	return ft.fsAttrCall(ctx, peerName, fsOpMkdir, newFSMsg().str(p).u32(mode))
}

func (ft *Tree) fsRemove(ctx context.Context, peerName, p string, kind uint8) error {
	if err := checkFSPaths(p); err != nil {
		return err
	}
	_, _, err := ft.call(ctx, peerName, fsOpRemove, newFSMsg().str(p).u8(kind))
	return err
}

func (ft *Tree) fsRename(ctx context.Context, peerName, from, to string) error {
	if err := checkFSPaths(from, to); err != nil {
		return err
	}
	_, _, err := ft.call(ctx, peerName, fsOpRename, newFSMsg().str(from).str(to))
	return err
}

func (ft *Tree) fsSymlink(ctx context.Context, peerName, p, target string) (fsAttr, error) {
	if err := checkFSPaths(p, target); err != nil {
		return fsAttr{}, err
	}
	return ft.fsAttrCall(ctx, peerName, fsOpSymlink, newFSMsg().str(p).str(target))
}

type fsStatFSReply struct {
	totalBytes, freeBytes, availBytes uint64
	totalFiles, freeFiles             uint64
}

func (ft *Tree) fsStatFS(ctx context.Context, peerName, p string) (fsStatFSReply, error) {
	if err := checkFSPaths(p); err != nil {
		return fsStatFSReply{}, err
	}
	d, _, err := ft.call(ctx, peerName, fsOpStatFS, newFSMsg().str(p))
	if err != nil {
		return fsStatFSReply{}, err
	}
	var r fsStatFSReply
	r.totalBytes = d.u64()
	r.freeBytes = d.u64()
	r.availBytes = d.u64()
	r.totalFiles = d.u64()
	r.freeFiles = d.u64()
	if d.err != nil || len(d.b) != 0 {
		return fsStatFSReply{}, fsErrf(fsErrInval, "malformed reply")
	}
	return r, nil
}

func (ft *Tree) fsAttrCall(ctx context.Context, peerName string, op byte, req fsMsg) (fsAttr, error) {
	d, _, err := ft.call(ctx, peerName, op, req)
	if err != nil {
		return fsAttr{}, err
	}
	a := d.attr()
	if d.err != nil || len(d.b) != 0 {
		return fsAttr{}, fsErrf(fsErrInval, "malformed reply")
	}
	return a, nil
}

func (ft *Tree) stat(ctx context.Context, peerName, p string) (fsAttr, error) {
	if err := checkFSPaths(p); err != nil {
		return fsAttr{}, err
	}
	return ft.fsAttrCall(ctx, peerName, fsOpStat, newFSMsg().str(p))
}

func (ft *Tree) read(ctx context.Context, peerName, p string, off uint64, count uint32) (data []byte, eof bool, a fsAttr, err error) {
	if err := checkFSPaths(p); err != nil {
		return nil, false, fsAttr{}, err
	}
	d, _, err := ft.call(ctx, peerName, fsOpRead, newFSMsg().str(p).u64(off).u32(count))
	if err != nil {
		return nil, false, fsAttr{}, err
	}
	eofFlag := d.u8()
	a = d.attr()
	data = d.data()
	if d.err != nil || len(d.b) != 0 || eofFlag > 1 {
		return nil, false, fsAttr{}, fsErrf(fsErrInval, "malformed reply")
	}
	return data, eofFlag == 1, a, nil
}

func (ft *Tree) fsWrite(ctx context.Context, peerName, p string, off uint64, data []byte, durable bool) (uint32, fsAttr, [8]byte, error) {
	if err := checkFSPaths(p); err != nil {
		return 0, fsAttr{}, [8]byte{}, err
	}
	var flag uint8
	if durable {
		flag = 1
	}
	need := 2 + len(p) + 8 + 1 + 4 + len(data)
	msg := make(fsMsg, 0, need).str(p).u64(off).u8(flag).data(data)
	d, verf, err := ft.call(ctx, peerName, fsOpWrite, msg)
	if err != nil {
		return 0, fsAttr{}, [8]byte{}, err
	}
	n := d.u32()
	a := d.attr()
	if d.err != nil || len(d.b) != 0 {
		return 0, fsAttr{}, [8]byte{}, fsErrf(fsErrInval, "malformed reply")
	}
	if n > uint32(len(data)) {
		return 0, fsAttr{}, [8]byte{}, fsErrf(fsErrIO, "invalid write count %d > %d", n, len(data))
	}
	return n, a, verf, nil
}

type fsSetAttrReq struct {
	mask  uint8
	mode  uint32
	size  uint64
	atime fsTime
	mtime fsTime
}

func (ft *Tree) fsSetAttr(ctx context.Context, peerName, p string, sa fsSetAttrReq) (fsAttr, error) {
	if err := checkFSPaths(p); err != nil {
		return fsAttr{}, err
	}
	return ft.fsAttrCall(ctx, peerName, fsOpSetAttr, newFSMsg().str(p).u8(sa.mask).u32(sa.mode).u64(sa.size).time(sa.atime).time(sa.mtime))
}

func (ft *Tree) fsFsync(ctx context.Context, peerName, p string) ([8]byte, error) {
	if err := checkFSPaths(p); err != nil {
		return [8]byte{}, err
	}
	_, verf, err := ft.call(ctx, peerName, fsOpFsync, newFSMsg().str(p))
	return verf, err
}

func fsRPCStatus(err error) peer.Status {
	switch {
	case errors.Is(err, errPeerDown), errors.Is(err, errPaused), errors.Is(err, errFSClosed):
		return peer.StatusUnavailable
	case errors.Is(err, os.ErrNotExist):
		return peer.StatusNotFound
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		return peer.StatusForbidden
	case errors.Is(err, os.ErrExist), errors.Is(err, syscall.ENOTEMPTY):
		return peer.StatusConflict
	case errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENAMETOOLONG):
		return peer.StatusBadRequest
	}
	if _, ok := errors.AsType[fsPeerError](err); ok {
		return peer.StatusBadRequest
	}
	return peer.StatusBadGateway
}
