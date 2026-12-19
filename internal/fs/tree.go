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
	"os/user"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	fsDialTimeout     = 5 * time.Second
	fsHeaderTimeout   = 30 * time.Second
	fsDialBackoffInit = time.Second
	fsDialBackoffMax  = 10 * time.Second
	fsRoamTightenTTL  = 4 * time.Second
)

type laneKey struct {
	peer string
	data bool
}

func (k laneKey) String() string {
	if k.data {
		return k.peer + "/data"
	}
	return k.peer
}

type fsOpInfo struct {
	dataLane   bool
	idempotent bool
	bulk       bool
	timeout    time.Duration
}

var fsOps = [...]fsOpInfo{
	fsOpStat:        {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpReadDir:     {idempotent: true, timeout: fsMetaTimeout},
	fsOpReadlink:    {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpRead:        {dataLane: true, idempotent: true, timeout: fsIOTimeout},
	fsOpWrite:       {dataLane: true, idempotent: true, timeout: fsIOTimeout},
	fsOpCreate:      {timeout: fsIOTimeout},
	fsOpMkdir:       {timeout: fsIOTimeout},
	fsOpSymlink:     {timeout: fsIOTimeout},
	fsOpRemove:      {timeout: fsIOTimeout},
	fsOpRename:      {timeout: fsIOTimeout},
	fsOpSetAttr:     {idempotent: true, timeout: fsIOTimeout},
	fsOpFsync:       {dataLane: true, idempotent: true, timeout: fsIOTimeout},
	fsOpStatFS:      {idempotent: true, timeout: fsMetaTimeout / 2},
	fsOpTarGet:      {bulk: true, timeout: fsIOTimeout},
	fsOpTarPut:      {bulk: true, timeout: fsIOTimeout},
	fsOpManifest:    {idempotent: true, timeout: fsIOTimeout},
	fsOpReadDirNext: {idempotent: true, timeout: fsMetaTimeout},
	fsOpCloseHandle: {idempotent: true, timeout: fsMetaTimeout / 2},
}

type dialFail struct {
	until   time.Time
	backoff time.Duration
	err     error
}

type mountHooks struct {
	FlushCaches func(reclaim bool)
	MountRoot   func() (string, bool)
}

// Tree serves local filesystem streams (OpFS, OpCP) and pools interactive
// client connections to peer filesystems.
type Tree struct {
	b       *peer.Node
	logf    peer.Logf
	homeDir string

	gate          *peer.StreamGate
	closeCtx      context.Context
	cancelClose   context.CancelFunc
	inbound       atomic.Int32
	mount         atomic.Pointer[mountHooks]
	pseudoDevs    pseudoDevCache
	createdWrites createdWriteCache

	mu          sync.RWMutex
	pool        map[laneKey]*fsPeerConn
	bulks       map[*fsBulk]struct{}
	inboundIdle map[*idleTracker]func()
	dialing     map[laneKey]*dialWait
	dialBackoff map[string]dialFail
	dialWG      sync.WaitGroup

	closeOnce sync.Once
}

func resolveHomeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	return ""
}

// NewTree constructs a filesystem Tree bound to b and gate.
func NewTree(b *peer.Node, gate *peer.StreamGate, logf peer.Logf) *Tree {
	closeCtx, cancelClose := context.WithCancel(gate.CloseContext())
	return &Tree{
		b:           b,
		logf:        logf,
		homeDir:     resolveHomeDir(),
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

func (ft *Tree) clearDialBackoff(peerName string) {
	var key string
	if peerName != "" {
		key = ft.canonicalPeer(peerName)
	}
	ft.mu.Lock()
	if key == "" {
		clear(ft.dialBackoff)
	} else {
		delete(ft.dialBackoff, key)
	}
	ft.mu.Unlock()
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
		ft.flushCaches(true)
	}
}

func (ft *Tree) OnRouteChange() {
	var nm peer.Net
	hasNode := ft.b != nil
	if hasNode {
		nm = ft.b.Net()
	}
	ft.mu.Lock()
	if ft.isClosed() {
		ft.mu.Unlock()
		return
	}
	clear(ft.dialBackoff)
	var idleConns, activeConns, revokedConns []*fsPeerConn
	for k, c := range ft.pool {
		if hasNode && !peer.IsSelfQuery(nm, k.peer) {
			if _, err := peer.ResolvePeerNode(nm, k.peer); err != nil {
				delete(ft.pool, k)
				revokedConns = append(revokedConns, c)
				continue
			}
		}
		if c.tryCloseIdle() {
			delete(ft.pool, k)
			idleConns = append(idleConns, c)
		} else {
			activeConns = append(activeConns, c)
		}
	}
	bulks := make([]*fsBulk, 0, len(ft.bulks))
	for b := range ft.bulks {
		bulks = append(bulks, b)
	}
	ft.mu.Unlock()

	for _, c := range revokedConns {
		c.fail(errPeerDown, false)
	}
	for _, c := range idleConns {
		_ = c.conn.Close()
	}
	for _, c := range activeConns {
		c.tightenReadDeadline(fsRoamTightenTTL)
	}
	for _, b := range bulks {
		b.tightenDeadline(fsBulkRoamTimeout)
	}
}

func (ft *Tree) OnMemoryPressure() {
	ft.flushCaches(true)
	ft.mu.Lock()
	var idleConns []*fsPeerConn
	if !ft.isClosed() {
		ft.pruneDialBackoffLocked(time.Now())
		for k, c := range ft.pool {
			if c.tryCloseIdle() {
				delete(ft.pool, k)
				idleConns = append(idleConns, c)
			}
		}
	}
	ft.mu.Unlock()
	for _, c := range idleConns {
		_ = c.conn.Close()
	}
	ft.closeIdleInbound(0)
}

func (ft *Tree) flushCaches(reclaim bool) {
	if h := ft.mount.Load(); h != nil && h.FlushCaches != nil {
		h.FlushCaches(reclaim)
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
		ft.createdWrites.close()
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
	rt.Handle(peer.OpCP, peer.RouteLocal, peer.FlagStream, ft.serveLocalCP)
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
	hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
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
		dirs:          &dirHandleTable{},
		createdWrites: &ft.createdWrites,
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
	if ft.b != nil {
		nm := ft.b.Net()
		if peer.IsSelfQuery(nm, trimmed) {
			return peer.SelfHostName(nm)
		}
		if p, ok, err := peer.MatchPeer(nm, trimmed); err == nil && ok && p.Name != "" {
			return p.Name
		}
	}
	return strings.ToLower(trimmed)
}

func (ft *Tree) dialPeer(ctx context.Context, peerName string) (net.Conn, netip.Addr, error) {
	peerName = strings.TrimSpace(peerName)
	var nm peer.Net
	if ft.b != nil {
		nm = ft.b.Net()
	}
	if peer.IsSelfQuery(nm, peerName) {
		local, remote := pipe()
		go ft.serveFS(remote, nil)
		return local, netip.Addr{}, nil
	}
	if ft.b == nil {
		return nil, netip.Addr{}, errPeerDown
	}
	p, err := peer.ResolvePeerNode(nm, peerName)
	if err != nil {
		return nil, netip.Addr{}, fsPeerError{err}
	}
	dctx, cancel := context.WithTimeout(ctx, fsDialTimeout)
	defer cancel()
	conn, head, err := peer.OpenStream(dctx, ft.b.DialPeer, "tcp", p.Addr, peer.OpFS, 0, nil, nil, fsHeaderTimeout)
	if err != nil {
		return nil, netip.Addr{}, fmt.Errorf("%s: %w", peerName, err)
	}
	if head.PeerOS != "" {
		ft.b.RecordPeerOS(p.Name, head.PeerOS)
	}
	return conn, p.IP, nil
}

type fsReply struct {
	op        byte
	payload   []byte
	err       error
	retryable bool
	sent      bool
}

type pendingReq struct {
	ch         chan fsReply
	timeout    time.Duration
	idempotent bool
	sent       bool
}

type fsPeerConn struct {
	ft      *Tree
	poolKey laneKey
	conn    net.Conn
	dw      *sys.DeadlineWriter
	untrack func()
	verf    [8]byte

	writeCh chan fsOutFrame
	done    chan struct{}

	mu      sync.Mutex
	closed  bool
	nextTag uint32
	baseAt  time.Time
	roamDL  time.Time
	pending map[uint32]pendingReq
}

func newFSPeerConn(ft *Tree, poolKey laneKey, conn net.Conn, untrack func()) *fsPeerConn {
	c := &fsPeerConn{
		ft:      ft,
		poolKey: poolKey,
		conn:    conn,
		dw:      &sys.DeadlineWriter{W: conn, IODeadline: sys.IODeadline{Set: conn.SetWriteDeadline, Timeout: fsIOTimeout}},
		untrack: untrack,
		writeCh: make(chan fsOutFrame, fsMaxInFlight),
		done:    make(chan struct{}),
		pending: make(map[uint32]pendingReq),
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

func (c *fsPeerConn) pendingScanLocked() (maxT time.Duration, allIdem bool) {
	allIdem = true
	for _, p := range c.pending {
		if p.timeout > maxT {
			maxT = p.timeout
		}
		if !p.idempotent {
			allIdem = false
		}
	}
	return maxT, allIdem
}

func (c *fsPeerConn) applyReadDeadlineLocked(maxT time.Duration, allIdem bool) {
	if !allIdem {
		c.roamDL = time.Time{}
	}
	dl := c.baseAt.Add(maxT)
	if !c.roamDL.IsZero() && c.roamDL.Before(dl) {
		dl = c.roamDL
	}
	_ = c.conn.SetReadDeadline(dl)
}

func (c *fsPeerConn) syncReadDeadlineLocked() {
	if c.closed {
		return
	}
	if len(c.pending) == 0 {
		c.roamDL = time.Time{}
		_ = c.conn.SetReadDeadline(time.Time{})
		return
	}
	c.applyReadDeadlineLocked(c.pendingScanLocked())
}

func (c *fsPeerConn) tightenReadDeadline(d time.Duration) {
	c.mu.Lock()
	tighten := false
	if !c.closed && len(c.pending) > 0 {
		if maxT, allIdem := c.pendingScanLocked(); allIdem {
			tighten = true
			dl := time.Now().Add(d)
			if c.roamDL.IsZero() || dl.Before(c.roamDL) {
				c.roamDL = dl
				c.applyReadDeadlineLocked(maxT, true)
			}
		}
	}
	c.mu.Unlock()
	if tighten {
		c.dw.Tighten(d)
	}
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
	if ft.pool[c.poolKey] == c {
		delete(ft.pool, c.poolKey)
	}
	if cause != nil {
		return fmt.Errorf("yo-fs stream to %s closed: %w", c.poolKey, cause)
	}
	return fmt.Errorf("yo-fs stream to %s closed", c.poolKey)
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
		c.roamDL = time.Time{}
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

func (ft *Tree) installDialConnLocked(key laneKey, baseKey string, w *dialWait, conn net.Conn, peerIP netip.Addr, dialErr error) (res *fsPeerConn, startConn *fsPeerConn, closeConn bool, err error) {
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
		c := newFSPeerConn(ft, key, conn, untrack)
		if ft.pool == nil {
			ft.pool = make(map[laneKey]*fsPeerConn)
		}
		ft.pool[key] = c
		delete(ft.dialBackoff, baseKey)
		return c, c, false, nil
	}
	if _, isPeerErr := errors.AsType[fsPeerError](err); !isPeerErr && !ft.isClosed() && !ft.isPaused() {
		now := time.Now()
		ft.pruneDialBackoffLocked(now)
		next := fsDialBackoffInit
		if prev, ok := ft.dialBackoff[baseKey]; ok && prev.backoff > 0 && !dialBackoffExpired(now, prev) {
			next = min(prev.backoff*2, fsDialBackoffMax)
		}
		if ft.dialBackoff == nil {
			ft.dialBackoff = make(map[string]dialFail)
		}
		ft.dialBackoff[baseKey] = dialFail{
			until:   now.Add(next),
			backoff: next,
			err:     err,
		}
	}
	return nil, nil, false, err
}

func (ft *Tree) peerConnLane(ctx context.Context, peerName string, dataLane bool) (*fsPeerConn, error) {
	if ft.isClosed() {
		return nil, errFSClosed
	}
	if ft.isPaused() {
		return nil, errPaused
	}

	fastKey := laneKey{peer: peerName, data: dataLane}
	ft.mu.RLock()
	fastHit := ft.pool[fastKey]
	ft.mu.RUnlock()
	if fastHit != nil && !fastHit.isClosed() {
		return fastHit, nil
	}

	baseKey := ft.canonicalPeer(peerName)
	poolKey := laneKey{peer: baseKey, data: dataLane}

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
		if c := ft.pool[poolKey]; c != nil && !c.isClosed() {
			hit = c
		} else if bf, ok := ft.dialBackoff[baseKey]; ok {
			now := time.Now()
			if now.Before(bf.until) {
				retErr = bf.err
			} else if dialBackoffExpired(now, bf) {
				delete(ft.dialBackoff, baseKey)
			}
		}
		if hit == nil && retErr == nil {
			if w := ft.dialing[poolKey]; w != nil {
				wait = w
			} else if err := ctx.Err(); err != nil {
				retErr = err
			} else {
				wait = &dialWait{done: make(chan struct{})}
				if ft.dialing == nil {
					ft.dialing = make(map[laneKey]*dialWait)
				}
				ft.dialing[poolKey] = wait
				ft.dialWG.Add(1)
				go func() {
					defer ft.dialWG.Done()
					conn, peerIP, derr := ft.dialPeer(ft.closeCtx, peerName)
					ft.mu.Lock()
					_, startConn, closeConn, _ := ft.installDialConnLocked(poolKey, baseKey, wait, conn, peerIP, derr)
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
	c.pending[tag] = pendingReq{ch: ch, timeout: info.timeout, idempotent: info.idempotent}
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
		return fsDec{}, [8]byte{}, true, fmt.Errorf("yo-fs stream to %s closed", c.poolKey)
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
	_, d, verf, retryable, err := ft.callOnce(ctx, peerName, op, req)
	if err != nil && retryable && ctx.Err() == nil && !ft.isClosed() && !ft.isPaused() {
		_, d, verf, _, err = ft.callOnce(ctx, peerName, op, req)
	}
	return d, verf, err
}

func (ft *Tree) callOnce(ctx context.Context, peerName string, op byte, req fsMsg) (*fsPeerConn, fsDec, [8]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, fsDec{}, [8]byte{}, false, err
	}
	info := fsOps[op]
	var c *fsPeerConn
	var tag uint32
	ch := make(chan fsReply, 1)
	for attempt := range 2 {
		var err error
		c, err = ft.peerConnLane(ctx, peerName, info.dataLane)
		if err != nil {
			return nil, fsDec{}, [8]byte{}, false, err
		}
		var ok bool
		if tag, ok = c.reserveTag(info, ch); ok {
			break
		}
		dropErr := ft.detachConn(c, nil)
		if attempt == 1 {
			return nil, fsDec{}, [8]byte{}, false, dropErr
		}
	}
	d, verf, retryable, err := c.roundTrip(ctx, op, info, tag, ch, req)
	return c, d, verf, retryable, err
}

const fsBulkRoamTimeout = 8 * time.Second

type fsBulk struct {
	ft      *Tree
	op      byte
	conn    net.Conn
	br      *bufio.Reader
	dr      deadlineBufReader
	dw      sys.DeadlineWriter
	untrack func()
	stop    func() bool
}

func (b *fsBulk) Read(p []byte) (int, error)  { return b.dr.Read(p) }
func (b *fsBulk) Write(p []byte) (int, error) { return b.dw.Write(p) }

func (b *fsBulk) tightenDeadline(d time.Duration) {
	if b.op == fsOpTarPut {
		b.dw.Tighten(d)
		return
	}
	b.dr.Tighten(d)
}

func (b *fsBulk) Close() error {
	b.ft.mu.Lock()
	delete(b.ft.bulks, b)
	b.ft.mu.Unlock()
	b.dr.Clear()
	b.dw.Clear()
	b.stop()
	b.untrack()
	return b.conn.Close()
}

func (ft *Tree) openBulk(ctx context.Context, peerName string, op byte, req fsMsg) (*fsBulk, error) {
	if ft.isClosed() {
		return nil, errFSClosed
	}
	if ft.isPaused() {
		return nil, errPaused
	}
	conn, peerIP, err := ft.dialPeer(ctx, peerName)
	if err != nil {
		return nil, err
	}
	untrack, ok := ft.gate.TrackPeer(conn, peerIP)
	if !ok {
		if ft.isClosed() {
			return nil, errFSClosed
		}
		return nil, errPaused
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	b := &fsBulk{
		ft:      ft,
		op:      op,
		conn:    conn,
		br:      br,
		dr:      deadlineBufReader{br: br, IODeadline: sys.IODeadline{Set: conn.SetReadDeadline, Timeout: fsBulkStallTimeout}},
		dw:      sys.DeadlineWriter{W: conn, IODeadline: sys.IODeadline{Set: conn.SetWriteDeadline, Timeout: fsBulkStallTimeout}},
		untrack: untrack,
		stop:    context.AfterFunc(ctx, func() { _ = conn.Close() }),
	}
	if err := bulkHandshake(conn, b.br, op, req); err != nil {
		_ = b.Close()
		return nil, err
	}
	ft.mu.Lock()
	if ft.bulks == nil {
		ft.bulks = make(map[*fsBulk]struct{})
	}
	ft.bulks[b] = struct{}{}
	ft.mu.Unlock()
	ft.clearDialBackoff(peerName)
	return b, nil
}

func checkFSPaths(ps ...string) error {
	for _, p := range ps {
		if len(p) > maxFSPath {
			return fsErrf(fsErrNameTooLong, "path exceeds %d bytes", maxFSPath)
		}
	}
	return nil
}

func (ft *Tree) manifest(ctx context.Context, peerName, p, rootName string, flags uint8) ([]byte, bool, error) {
	if err := checkFSPaths(p, rootName); err != nil {
		return nil, false, err
	}
	d, _, err := ft.call(ctx, peerName, fsOpManifest, newFSMsg().str(p).str(rootName).u8(flags))
	if err != nil {
		return nil, false, err
	}
	respFlags := d.u8()
	if d.err != nil || respFlags&^manifestRespTruncated != 0 {
		return nil, false, fsErrf(fsErrInval, "malformed manifest reply")
	}
	trunc := respFlags&manifestRespTruncated != 0
	if len(d.b) == 0 {
		return nil, trunc, nil
	}
	if err := validateTarSkipManifest(d.b); err != nil {
		return nil, false, err
	}
	return slices.Clone(d.b), trunc, nil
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
