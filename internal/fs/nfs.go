//go:build darwin && !ios

package fs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type nfsPeerGate struct {
	sem   chan struct{}
	total int
}

// nfsServer serves an NFSv3 loopback facade backed by a Tree.
type nfsServer struct {
	ft         *Tree
	peers      func() []string
	opUID      uint32
	opGID      uint32
	ln         net.Listener
	unregMount func()
	handlePath string
	boot       [8]byte
	started    fsTime
	mounted    atomic.Bool

	mu        sync.Mutex
	nextID    uint64
	byID      map[uint64]*nfsNode
	byKey     map[nfsKey]*nfsNode
	nodes     lruList[*nfsNode]
	dc        nfsDirCache
	peerGates map[string]*nfsPeerGate
	conns     map[net.Conn]struct{}
	rootPeers []string
	rootMtime fsTime
	rootGen   uint64
	mutGen    uint64
	closed    bool
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	serveDone chan struct{}
	closeOnce sync.Once
}

// newNFSServer constructs an NFSv3 server exporting peers over ft.
func newNFSServer(ft *Tree, peers func() []string, ln net.Listener, stateDir string) *nfsServer {
	ctx, cancel := context.WithCancel(context.Background())
	started := fsTime{sec: time.Now().Unix()}
	s := &nfsServer{
		ft:        ft,
		peers:     peers,
		opUID:     uint32(os.Getuid()),
		opGID:     uint32(os.Getgid()),
		ln:        ln,
		started:   started,
		rootMtime: started,
		rootGen:   1,
		mutGen:    1,
		nextID:    2,
		byID:      map[uint64]*nfsNode{},
		byKey:     map[nfsKey]*nfsNode{},
		dc:        newNFSDirCache(),
		peerGates: map[string]*nfsPeerGate{},
		conns:     map[net.Conn]struct{}{},
		ctx:       ctx,
		cancel:    cancel,
	}
	_, _ = rand.Read(s.boot[:])
	rootKey := nfsKey{path: "/"}
	root := &nfsNode{key: rootKey, mapPath: "/", id: 1, fid: nfsFileID(rootKey), pinned: true, fileType: fsTypeDir}
	s.byID[1] = root
	s.byKey[root.mapKey()] = root
	if stateDir != "" {
		s.handlePath = filepath.Join(stateDir, nfsHandlesFile)
		s.loadHandles()
	}
	s.unregMount = ft.registerMount(mountHooks{
		ClearDirCache: s.clearDirCache,
		InvalidateDir: s.invalidateDir,
		MountRoot: func() (string, bool) {
			if !s.mounted.Load() {
				return "", false
			}
			return platformMountRoot()
		},
	})
	return s
}

func (s *nfsServer) setMounted(v bool) {
	s.mounted.Store(v)
}

func (s *nfsServer) peekFHPeer(b []byte) string {
	if len(b) < 20 || binary.BigEndian.Uint32(b[:4]) != 16 {
		return ""
	}
	id := binary.BigEndian.Uint64(b[12:20])
	if id <= 1 || [8]byte(b[4:12]) != s.boot {
		return ""
	}
	s.mu.Lock()
	var peerName string
	if n := s.byID[id]; n != nil {
		peerName = n.key.peer
	}
	s.mu.Unlock()
	return peerName
}

func (s *nfsServer) acquirePeerSlot(ctx context.Context, peerName string) (func(), uint32) {
	s.mu.Lock()
	g := s.peerGates[peerName]
	if g == nil {
		g = &nfsPeerGate{sem: make(chan struct{}, nfsMaxPeerCalls)}
		s.peerGates[peerName] = g
	}
	g.total++
	s.mu.Unlock()

	releaseTotal := func() {
		s.mu.Lock()
		g.total--
		if g.total <= 0 && s.peerGates[peerName] == g {
			delete(s.peerGates, peerName)
		}
		s.mu.Unlock()
	}
	select {
	case g.sem <- struct{}{}:
		return func() {
			<-g.sem
			releaseTotal()
		}, nfs3OK
	case <-ctx.Done():
		releaseTotal()
		return nil, s.status(ctx.Err())
	}
}

func (s *nfsServer) trackConn(c net.Conn) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = c.Close()
		return false
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	return true
}

// Start begins accepting connections on the listener passed to newNFSServer.
func (s *nfsServer) Start() {
	if s.ln == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.serveDone != nil {
		s.mu.Unlock()
		return
	}
	done := make(chan struct{})
	s.serveDone = done
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.serve()
	}()
}

func (s *nfsServer) serve() {
	for {
		c, err := peer.AcceptConn(s.ctx.Done(), s.ln)
		if err != nil {
			_ = s.ln.Close()
			return
		}
		if c == nil {
			return
		}
		if _, ok := c.(*net.TCPConn); ok {
			peer.SetNoDelay(c)
		} else {
			sys.TuneUnixConn(c)
		}
		if !s.trackConn(c) {
			return
		}
		go s.serveConn(c)
	}
}

// Close stops accepting connections, drains active calls, and checkpoints handles.
func (s *nfsServer) Close() {
	s.closeOnce.Do(func() {
		s.unregMount()
		s.mu.Lock()
		s.closed = true
		s.dc.clear()
		s.cancel()
		serveDone := s.serveDone
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
		// Persist handles before releasing s.ln so a restarting daemon cannot
		// bind the NFS endpoint before the checkpoint is written.
		s.saveHandles()
		if s.ln != nil {
			_ = s.ln.Close()
		}
		if serveDone != nil {
			<-serveDone
		}
	})
}

func (s *nfsServer) status(err error) uint32 {
	if errors.Is(err, errFSClosed) || s.ft.isClosed() {
		return nfs3ErrIO
	}
	if errors.Is(err, errPaused) || s.ft.isPaused() {
		return nfs3ErrJukebox
	}
	if fe, ok := errors.AsType[*fsError](err); ok && int(fe.Code) < len(nfsStatOfFSErr) {
		if st := nfsStatOfFSErr[fe.Code]; st != 0 {
			return st
		}
	}
	return nfs3ErrIO
}

func (s *nfsServer) fhArg(c *nfsCall) (nfsKey, uint64, uint64, uint32) {
	fh := c.d.opaque(64)
	if c.d.err != nil {
		return nfsKey{}, 0, 0, nfs3ErrInval
	}
	return s.node(fh)
}

func (s *nfsServer) dirArg(c *nfsCall) (dir nfsKey, dirID uint64, child nfsKey, name string, st uint32) {
	fh := c.d.opaque(64)
	name = c.d.str()
	if c.d.err != nil {
		return dir, 0, child, "", nfs3ErrInval
	}
	if dir, dirID, _, st = s.node(fh); st != nfs3OK {
		return
	}
	switch kind := nfsKindOf(dir); {
	case kind != nfsKindRoot && kind != nfsKindPeerRoot && kind != nfsKindRemote:
		return dir, dirID, child, name, nfs3ErrNotDir
	case len(name) > 255:
		return dir, dirID, child, name, nfs3ErrNameTooLong
	case name == "" || strings.ContainsAny(name, "/\x00"):
		return dir, dirID, child, name, nfs3ErrInval
	}
	return dir, dirID, nfsKey{peer: dir.peer, path: path.Join(dir.path, name)}, name, nfs3OK
}

func (s *nfsServer) childArg(c *nfsCall) (dir nfsKey, dirID uint64, child nfsKey, name string, st uint32) {
	dir, dirID, child, name, st = s.dirArg(c)
	if st == nfs3OK && (name == "." || name == "..") {
		return dir, dirID, nfsKey{}, "", nfs3ErrInval
	}
	return dir, dirID, child, name, st
}

func (s *nfsServer) nfsNull(_ context.Context, c *nfsCall) (xdr, uint32) {
	return rpcReplyHeader(c.xid, 0), nfs3OK
}

// nfsPerm rejects unsupported LINK and MKNOD with RFC 1813 NFS3ERR_PERM (EPERM).
// macOS's NFS kext (nfs_maperr) omits NFS3ERR_NOTSUPP and maps it to EIO.
func (s *nfsServer) nfsPerm(_ context.Context, _ *nfsCall) (xdr, uint32) {
	return nil, nfs3ErrPerm
}

func (s *nfsServer) nfsGetattr(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, id, fid, st := s.fhArg(c)
	if st != nfs3OK {
		return nil, st
	}
	a, st := s.attrOfIDs(ctx, k, id, fid)
	if st != nfs3OK {
		return nil, st
	}
	return c.replyBuf(84).fattr(a), nfs3OK
}

func (s *nfsServer) nfsSetattr(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, id, fid, st := s.fhArg(c)
	sa := c.d.sattr()
	var hasGuard bool
	var guardCtime fsTime
	switch c.d.u32() {
	case 0:
	case 1:
		hasGuard = true
		guardCtime = c.d.time()
	default:
		if c.d.err == nil {
			c.d.err = errNFSBadXDR
		}
	}
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	if nfsKindOf(k) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	if hasGuard {
		cur, err := s.ft.stat(ctx, k.peer, k.path)
		if err != nil {
			return nil, s.status(err)
		}
		if !nfsTimeMatch(cur.ctime, guardCtime) {
			a := s.remoteAttr(cur, fid)
			return xdr{}.wcc(&a), nfs3ErrNotSync
		}
	}
	fa, err := s.ft.fsSetAttr(ctx, k.peer, k.path, sa)
	if err != nil {
		return nil, s.status(err)
	}
	s.mu.Lock()
	s.mutGen++
	if n := s.byID[id]; n != nil && fa.Type != 0 {
		n.fileType = fa.Type
	}
	s.mu.Unlock()
	a := s.remoteAttr(fa, fid)
	return c.replyBuf(116).wcc(&a), nfs3OK
}

func (s *nfsServer) nfsLookup(ctx context.Context, c *nfsCall) (xdr, uint32) {
	dir, dirID, child, name, st := s.dirArg(c)
	if st != nfs3OK {
		return nil, st
	}
	failWithDir := func(code uint32) (xdr, uint32) {
		return xdr{}.optPostAttr(s.synthPostAttr(dir)), code
	}
	switch {
	case name == ".":
		child = dir
	case name == "..":
		if nfsKindOf(dir) == nfsKindRemote {
			s.mu.Lock()
			ft := uint8(0)
			if n := s.byID[dirID]; n != nil {
				ft = n.fileType
			}
			s.mu.Unlock()
			if ft != 0 && ft != fsTypeDir {
				return nil, nfs3ErrNotDir
			}
			if ft == 0 {
				df, err := s.ft.stat(ctx, dir.peer, dir.path)
				if err != nil {
					return nil, s.status(err)
				}
				s.mu.Lock()
				if cur := s.byID[dirID]; cur != nil {
					cur.fileType = df.Type
				}
				s.mu.Unlock()
				if df.Type != fsTypeDir {
					return nil, nfs3ErrNotDir
				}
			}
		}
		child = nfsKey{peer: dir.peer, path: path.Dir(dir.path)}
		if dir.path == "/" {
			child = nfsKey{path: "/"}
		}
	case nfsKindOf(dir) == nfsKindRoot && name != nfsNeverIndex:
		if !slices.Contains(s.peerList(), name) {
			return failWithDir(nfs3ErrNoEnt)
		}
		child = nfsKey{peer: name, path: "/"}
	}
	switch nfsKindOf(child) {
	case nfsKindNeverIndex:
		id := s.handleFor(child)
		a, _ := s.attrOfIDs(ctx, child, id, nfsFileID(child))
		return c.replyBuf(196).fh(s.boot, id).postAttr(a).optPostAttr(s.synthPostAttr(dir)), nfs3OK
	case nfsKindHome:
		target, hst := s.homeTarget(ctx, child.peer)
		if hst != nfs3OK {
			if hst == nfs3ErrNoEnt {
				return failWithDir(hst)
			}
			return nil, hst
		}
		id := s.handleFor(child)
		a := s.homeAttr(child, len(target))
		return c.replyBuf(196).fh(s.boot, id).postAttr(a).optPostAttr(s.synthPostAttr(dir)), nfs3OK
	case nfsKindRoot:
		id := s.handleFor(child)
		ra, _, _ := s.rootDirState()
		da := s.synthPostAttr(dir)
		if dir == child {
			da = &ra
		}
		return c.replyBuf(196).fh(s.boot, id).postAttr(ra).optPostAttr(da), nfs3OK
	case nfsKindPeerRoot:
		id := s.handleFor(child)
		return c.replyBuf(196).fh(s.boot, id).postAttr(s.synthDir(child)).optPostAttr(s.synthPostAttr(dir)), nfs3OK
	}
	fa, err := s.ft.stat(ctx, child.peer, child.path)
	if err != nil {
		code := s.status(err)
		if code == nfs3ErrNoEnt {
			return failWithDir(code)
		}
		return nil, code
	}
	if name == "." && fa.Type != fsTypeDir {
		return nil, nfs3ErrNotDir
	}
	id, fid := s.handleForAttr(child, fa)
	return c.replyBuf(196).fh(s.boot, id).postAttr(s.remoteAttr(fa, fid)).optPostAttr(s.synthPostAttr(dir)), nfs3OK
}

func (s *nfsServer) nfsAccess(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, id, fid, st := s.fhArg(c)
	want := c.d.u32()
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	var granted uint32
	switch nfsKindOf(k) {
	case nfsKindRoot:
		granted = access3Read | access3Lookup | access3Execute
	case nfsKindPeerRoot:
		granted = access3All
	case nfsKindNeverIndex, nfsKindHome:
		granted = access3Read
	}
	a, st := s.attrOfIDs(ctx, k, id, fid)
	if st != nfs3OK {
		return nil, st
	}
	if nfsKindOf(k) == nfsKindRemote {
		granted = nfsAccessBits(a, c.uid, s.opUID, s.opGID)
	}
	return c.replyBuf(92).postAttr(a).u32(granted & want), nfs3OK
}

func nfsAccessBits(a nfsAttr, uid, opUID, opGID uint32) uint32 {
	isDir := a.ftype == nf3Dir
	if uid == 0 {
		r := uint32(access3All)
		if !isDir && a.mode&0o111 == 0 {
			r &^= access3Execute
		}
		if a.mode&0o222 == 0 {
			r &^= access3Modify | access3Extend | access3Delete
		}
		return r
	}
	bits := a.mode & 7
	if uid == opUID {
		if a.uid == opUID {
			bits = (a.mode >> 6) & 7
		} else if a.gid == opGID {
			bits = (a.mode >> 3) & 7
		}
	}
	var r uint32
	if bits&4 != 0 {
		r |= access3Read
	}
	if bits&2 != 0 && a.mode&0o222 != 0 {
		r |= access3Modify | access3Extend | access3Delete
	}
	if bits&1 != 0 {
		if isDir {
			r |= access3Lookup
		} else {
			r |= access3Execute
		}
	}
	return r
}

func rewriteRemoteSymlink(peerName, linkPath, target string) string {
	rewriteAbs := func(clean string) string {
		if clean == "/n" || strings.HasPrefix(clean, "/n/") {
			return clean
		}
		return "/n/" + peerName + clean
	}
	if strings.HasPrefix(target, "/") {
		return rewriteAbs(path.Clean(target))
	}
	dir := path.Dir(linkPath)
	depth := 0
	if dir != "/" && dir != "." {
		depth = strings.Count(strings.Trim(dir, "/"), "/") + 1
	}
	for seg := range strings.SplitSeq(target, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return rewriteAbs(path.Clean(dir + "/" + target))
			}
		default:
			depth++
		}
	}
	return target
}

func (s *nfsServer) nfsReadlink(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, _, _, st := s.fhArg(c)
	if st != nfs3OK {
		return nil, st
	}
	kind := nfsKindOf(k)
	if kind != nfsKindRemote && kind != nfsKindHome {
		return nil, nfs3ErrInval
	}
	if kind == nfsKindHome {
		target, hst := s.homeTarget(ctx, k.peer)
		if hst != nfs3OK {
			return nil, hst
		}
		a := s.homeAttr(k, len(target))
		return c.replyBuf(96 + len(target)).optPostAttr(&a).str(target), nfs3OK
	}
	target, err := s.ft.fsReadlink(ctx, k.peer, k.path)
	if err != nil {
		return nil, s.status(err)
	}
	target = rewriteRemoteSymlink(k.peer, k.path, target)
	return c.replyBuf(96 + len(target)).optPostAttr(nil).str(target), nfs3OK
}

func (s *nfsServer) nfsRead(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, id, fid, st := s.fhArg(c)
	off := c.d.u64()
	count := min(c.d.u32(), maxFSIOLen)
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	var (
		data []byte
		eof  bool
		a    nfsAttr
	)
	switch nfsKindOf(k) {
	case nfsKindRoot, nfsKindPeerRoot:
		return nil, nfs3ErrIsDir
	case nfsKindHome:
		return nil, nfs3ErrInval
	case nfsKindNeverIndex:
		a, _ = s.attrOfIDs(ctx, k, id, fid)
		eof = true
	default:
		var fa fsAttr
		var err error
		data, eof, fa, err = s.ft.read(ctx, k.peer, k.path, off, count)
		if err != nil {
			return nil, s.status(err)
		}
		s.recordFileType(id, fa.Type)
		a = s.remoteAttr(fa, fid)
	}
	if len(data) > 0 {
		c.tail = data
		return c.replyBuf(104).postAttr(a).u32(uint32(len(data))).b(eof).u32(uint32(len(data))), nfs3OK
	}
	return c.replyBuf(104).postAttr(a).u32(0).b(eof).opaque(nil), nfs3OK
}

func (s *nfsServer) nfsWrite(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, id, fid, st := s.fhArg(c)
	off := c.d.u64()
	count := c.d.u32()
	stable := c.d.u32()
	data := c.d.opaque(maxFSIOLen)
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil || stable > 2 || uint64(count) > uint64(len(data)) {
		return nil, nfs3ErrInval
	}
	data = data[:count]
	committed := uint32(2)
	if stable == 0 {
		committed = 0
	}
	switch nfsKindOf(k) {
	case nfsKindRoot, nfsKindPeerRoot:
		return nil, nfs3ErrIsDir
	case nfsKindHome:
		return nil, nfs3ErrInval
	case nfsKindNeverIndex:
		return nil, nfs3ErrAcces
	}
	n, fa, verf, err := s.ft.fsWrite(ctx, k.peer, k.path, off, data, stable != 0)
	if err != nil {
		return nil, s.status(err)
	}
	s.mu.Lock()
	s.mutGen++
	if node := s.byID[id]; node != nil && fa.Type != 0 {
		node.fileType = fa.Type
	}
	s.mu.Unlock()
	a := s.remoteAttr(fa, fid)
	return c.replyBuf(132).wcc(&a).u32(n).u32(committed).fixed(verf[:]), nfs3OK
}

func (s *nfsServer) newEntryReply(c *nfsCall, child nfsKey, fa fsAttr, dirID uint64) xdr {
	win := s.isWinPeer(child.peer)
	s.mu.Lock()
	s.mutGen++
	s.dc.invalidateSnap(dirID)
	id := s.handleForLocked(child, win)
	n := s.byID[id]
	if fa.Type != 0 {
		n.fileType = fa.Type
	}
	fid := n.fileID()
	s.mu.Unlock()
	return c.replyBuf(144).b(true).fh(s.boot, id).postAttr(s.remoteAttr(fa, fid)).wcc(nil)
}

func (s *nfsServer) nfsCreate(ctx context.Context, c *nfsCall) (xdr, uint32) {
	dir, dirID, child, _, st := s.childArg(c)
	how := c.d.u32()
	var sa fsSetAttrReq
	switch how {
	case 0, 1:
		sa = c.d.sattr()
	case 2:
		_ = c.d.take(8)
	default:
		return nil, nfs3ErrInval
	}
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	if nfsKindOf(dir) == nfsKindRoot || nfsKindOf(child) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	if how == 2 {
		return nil, nfs3ErrNotSupp
	}
	mode := uint32(0o644)
	if sa.mask&fsSetMode != 0 {
		mode = sa.mode
	}
	trunc := sa.mask&fsSetSize != 0 && sa.size == 0
	var createFlags uint8
	if how != 0 {
		createFlags |= fsCreateExcl
	}
	if trunc {
		createFlags |= fsCreateTrunc
	}
	fa, err := s.ft.fsCreate(ctx, child.peer, child.path, mode, createFlags)
	if err != nil {
		return nil, s.status(err)
	}
	if rest := sa.mask &^ fsSetMode; rest != 0 && !(rest == fsSetSize && trunc) {
		if fa, err = s.ft.fsSetAttr(ctx, child.peer, child.path, fsSetAttrReq{mask: rest, size: sa.size, atime: sa.atime, mtime: sa.mtime}); err != nil {
			s.mu.Lock()
			s.mutGen++
			s.dc.invalidateSnap(dirID)
			s.mu.Unlock()
			return nil, s.status(err)
		}
	}
	return s.newEntryReply(c, child, fa, dirID), nfs3OK
}

func (s *nfsServer) nfsMkdir(ctx context.Context, c *nfsCall) (xdr, uint32) {
	dir, dirID, child, _, st := s.childArg(c)
	sa := c.d.sattr()
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	if nfsKindOf(dir) == nfsKindRoot || nfsKindOf(child) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	mode := uint32(0o755)
	if sa.mask&fsSetMode != 0 {
		mode = sa.mode
	}
	fa, err := s.ft.fsMkdir(ctx, child.peer, child.path, mode)
	if err != nil {
		return nil, s.status(err)
	}
	if rest := sa.mask & (fsSetAtime | fsSetMtime); rest != 0 {
		if fa, err = s.ft.fsSetAttr(ctx, child.peer, child.path, fsSetAttrReq{mask: rest, atime: sa.atime, mtime: sa.mtime}); err != nil {
			s.mu.Lock()
			s.mutGen++
			s.dc.invalidateSnap(dirID)
			s.mu.Unlock()
			return nil, s.status(err)
		}
	}
	return s.newEntryReply(c, child, fa, dirID), nfs3OK
}

func (s *nfsServer) nfsSymlink(ctx context.Context, c *nfsCall) (xdr, uint32) {
	dir, dirID, child, _, st := s.childArg(c)
	_ = c.d.sattr()
	target := c.d.str()
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	if nfsKindOf(dir) == nfsKindRoot || nfsKindOf(child) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	fa, err := s.ft.fsSymlink(ctx, child.peer, child.path, target)
	if err != nil {
		return nil, s.status(err)
	}
	return s.newEntryReply(c, child, fa, dirID), nfs3OK
}

func (s *nfsServer) remove(ctx context.Context, c *nfsCall, kind uint8) (xdr, uint32) {
	dir, dirID, child, _, st := s.childArg(c)
	if st != nfs3OK {
		return nil, st
	}
	if nfsKindOf(dir) == nfsKindRoot || nfsKindOf(child) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	err := s.ft.fsRemove(ctx, child.peer, child.path, kind)
	win := s.isWinPeer(child.peer)
	s.mu.Lock()
	s.mutGen++
	s.dc.invalidateSnap(dirID)
	if err == nil {
		root := normKey(nfsKey{peer: child.peer, path: path.Clean("/" + child.path)}, win)
		if kind == fsRemoveFile {
			if n := s.byKey[root]; n != nil {
				if n.fileType == fsTypeDir {
					s.forgetLocked(child.peer, child.path, win)
				} else {
					s.dropNode(n)
				}
			}
		} else {
			s.forgetLocked(child.peer, child.path, win)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return nil, s.status(err)
	}
	return c.replyBuf(32).wcc(nil), nfs3OK
}

func (s *nfsServer) nfsRemove(ctx context.Context, c *nfsCall) (xdr, uint32) {
	return s.remove(ctx, c, fsRemoveFile)
}

func (s *nfsServer) nfsRmdir(ctx context.Context, c *nfsCall) (xdr, uint32) {
	return s.remove(ctx, c, fsRemoveDir)
}

func (s *nfsServer) nfsRename(ctx context.Context, c *nfsCall) (xdr, uint32) {
	fromDir, fromID, from, _, st1 := s.childArg(c)
	toDir, toID, to, _, st2 := s.childArg(c)
	if st1 != nfs3OK {
		return nil, st1
	}
	if st2 != nfs3OK {
		return nil, st2
	}
	if nfsKindOf(fromDir) == nfsKindRoot || nfsKindOf(toDir) == nfsKindRoot {
		return nil, nfs3ErrAcces
	}
	if from.peer != to.peer {
		return nil, nfs3ErrXDev
	}
	if nfsKindOf(from) != nfsKindRemote || nfsKindOf(to) != nfsKindRemote {
		return nil, nfs3ErrAcces
	}
	err := s.ft.fsRename(ctx, from.peer, from.path, to.path)
	win := s.isWinPeer(from.peer)
	s.mu.Lock()
	s.mutGen++
	s.dc.invalidateSnap(fromID)
	if toID != fromID {
		s.dc.invalidateSnap(toID)
	}
	if err == nil {
		s.renameKeys(from.peer, from.path, to.path, win)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, s.status(err)
	}
	return c.replyBuf(64).wcc(nil).wcc(nil), nfs3OK
}

func appendNFSDirEnt(dst xdr, boot [8]byte, plus bool, fileID, handleID uint64, name string, nextCookie uint64, attr *nfsAttr) xdr {
	dst = dst.b(true).u64(fileID).str(name).u64(nextCookie)
	if plus {
		if attr != nil {
			dst = dst.postAttr(*attr).b(true).fh(boot, handleID)
		} else {
			dst = dst.b(false).b(false)
		}
	}
	return dst
}

func nfsDirEntWireLen(name string, plus, hasAttr bool) int {
	n := 24 + ((len(name) + 3) &^ 3)
	if plus {
		if hasAttr {
			n += 112
		} else {
			n += 8
		}
	}
	return n
}

func readdirPageRange(n int, nameAt func(int) string, start, used, limit, dircount int, plus bool) (pageEnd int, eof, ok bool) {
	total := 2 + n
	dirUsed := 0
	for i := start; i < total; i++ {
		var name string
		hasAttr := false
		switch i {
		case 0:
			name = "."
		case 1:
			name = ".."
		default:
			name = nameAt(i - 2)
			hasAttr = true
		}
		entLen := nfsDirEntWireLen(name, plus, hasAttr)
		dirLen := nfsDirEntWireLen(name, false, false)
		if used+entLen+16 > limit || (plus && dirUsed+dirLen > dircount) {
			if i == start {
				return 0, false, false
			}
			return i, false, true
		}
		used += entLen
		dirUsed += dirLen
	}
	return total, true, true
}

func (s *nfsServer) readdirRoot(c *nfsCall, k nfsKey, id, cookie uint64, reqVerf []byte, dircount, limit uint32, plus bool) (xdr, uint32) {
	ra, rawPeers, dirGen := s.rootDirState()
	peers := make([]string, 0, len(rawPeers))
	for _, p := range rawPeers {
		if p == "." || p == ".." || p == nfsNeverIndex || strings.ContainsAny(p, "/\x00") {
			continue
		}
		peers = append(peers, p)
	}
	var verf, zeroVerf [8]byte
	binary.BigEndian.PutUint64(verf[:], dirGen)
	if cookie != 0 && !bytes.Equal(reqVerf, zeroVerf[:]) && !bytes.Equal(reqVerf, verf[:]) {
		return nil, nfs3ErrBadCookie
	}
	total := 2 + len(peers)
	if cookie > uint64(total) {
		return nil, nfs3ErrBadCookie
	}
	start := int(cookie)
	capHint := min(int(limit), max(total-start, 0)*160+128)
	out := c.replyBuf(capHint)
	bodyStart := len(out)
	out = out.postAttr(ra).fixed(verf[:])

	pageEnd, eof, ok := readdirPageRange(len(peers), func(i int) string { return peers[i] }, start, len(out)-bodyStart, int(limit), int(dircount), plus)
	if !ok {
		return nil, nfs3ErrTooSmall
	}
	for i := start; i < pageEnd; i++ {
		switch i {
		case 0:
			out = appendNFSDirEnt(out, s.boot, plus, nfsFileID(k), id, ".", uint64(i+1), nil)
		case 1:
			out = appendNFSDirEnt(out, s.boot, plus, 1, id, "..", uint64(i+1), nil)
		default:
			p := peers[i-2]
			pk := nfsKey{peer: p, path: "/"}
			pid := s.handleFor(pk)
			a := s.synthDir(pk)
			out = appendNFSDirEnt(out, s.boot, plus, a.fileid, pid, p, uint64(i+1), &a)
		}
	}
	return out.b(false).b(eof), nfs3OK
}

func (s *nfsServer) dirSnap(ctx context.Context, k nfsKey, id uint64, cookie, reqGen uint64) (nfsDirSnap, uint32) {
	for {
		s.mu.Lock()
		if cookie > 0 {
			n := s.byID[id]
			if n == nil {
				s.mu.Unlock()
				return nfsDirSnap{}, nfs3ErrBadCookie
			}
			s.touchLocked(n)
			snap, hit, valid := s.dc.validateCookie(id, cookie, reqGen)
			if !valid {
				s.mu.Unlock()
				return nfsDirSnap{}, nfs3ErrBadCookie
			}
			if hit {
				s.mu.Unlock()
				return snap, nfs3OK
			}
		}
		if f := s.dc.flights[id]; f != nil {
			s.mu.Unlock()
			select {
			case <-f.done:
				if f.st == nfs3OK {
					if cookie > 0 && f.snap.gen != reqGen {
						return nfsDirSnap{}, nfs3ErrBadCookie
					}
					return f.snap, nfs3OK
				}
				if f.leaderCanceled && ctx.Err() == nil {
					continue
				}
				return nfsDirSnap{}, f.st
			case <-ctx.Done():
				return nfsDirSnap{}, s.status(ctx.Err())
			}
		}
		fetchGen := s.mutGen
		f := &dirFlight{done: make(chan struct{})}
		s.dc.flights[id] = f
		s.mu.Unlock()

		failFlight := func(st uint32) (nfsDirSnap, uint32) {
			s.mu.Lock()
			f.st = st
			f.leaderCanceled = ctx.Err() != nil
			if s.dc.flights[id] == f {
				delete(s.dc.flights, id)
			}
			close(f.done)
			s.mu.Unlock()
			return nfsDirSnap{}, st
		}

		var curDir fsAttr
		if nfsKindOf(k) == nfsKindRemote {
			var serr error
			curDir, serr = s.ft.stat(ctx, k.peer, k.path)
			if serr != nil {
				return failFlight(s.status(serr))
			}
			if curDir.Type != fsTypeDir {
				return failFlight(nfs3ErrNotDir)
			}
		}
		list, err := s.ft.fsReadDir(ctx, k.peer, k.path)
		if err != nil {
			return failFlight(s.status(err))
		}
		if k.path == "/" {
			list = slices.DeleteFunc(list, func(e fsDirEntry) bool {
				return e.name == "~" || e.name == nfsNeverIndex
			})
		}
		s.mu.Lock()
		n := s.byID[id]
		if s.closed || n == nil {
			f.st = nfs3ErrStale
			if s.dc.flights[id] == f {
				delete(s.dc.flights, id)
			}
			close(f.done)
			s.mu.Unlock()
			return nfsDirSnap{}, nfs3ErrStale
		}
		s.touchLocked(n)
		if curDir.Type == fsTypeDir {
			n.fileType = fsTypeDir
		}
		cacheSnap := s.dc.flights[id] == f && s.mutGen == fetchGen
		snap := s.dc.put(id, list, fetchGen, curDir, cacheSnap)
		f.snap = snap
		f.st = nfs3OK
		if s.dc.flights[id] == f {
			delete(s.dc.flights, id)
		}
		close(f.done)
		s.mu.Unlock()
		if cookie > 0 && snap.gen != reqGen {
			return nfsDirSnap{}, nfs3ErrBadCookie
		}
		return snap, nfs3OK
	}
}

func (s *nfsServer) readdir(ctx context.Context, c *nfsCall, plus bool) (xdr, uint32) {
	k, id, dotFID, st := s.fhArg(c)
	cookie := c.d.u64()
	reqVerf := c.d.take(8)
	dircount := c.d.u32()
	limit := dircount
	if plus {
		limit = c.d.u32()
	}
	maxRec := uint32(nfsMaxRecord - 4096)
	dircount = min(dircount, maxRec)
	limit = min(limit, maxRec)
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	switch nfsKindOf(k) {
	case nfsKindRoot:
		return s.readdirRoot(c, k, id, cookie, reqVerf, dircount, limit, plus)
	case nfsKindPeerRoot, nfsKindRemote:
	default:
		return nil, nfs3ErrNotDir
	}
	var reqGen uint64
	if cookie != 0 {
		reqGen = binary.BigEndian.Uint64(reqVerf)
	}
	snap, st := s.dirSnap(ctx, k, id, cookie, reqGen)
	if st != nfs3OK {
		return nil, st
	}
	total := 2 + len(snap.ents)
	var verf [8]byte
	binary.BigEndian.PutUint64(verf[:], snap.gen)
	var start int
	switch cookie {
	case 0, 1, 2:
		start = int(cookie)
	default:
		idx, found := slices.BinarySearchFunc(snap.ents, cookie, func(e nfsDirEnt, target uint64) int {
			return cmp.Compare(e.cookie, target)
		})
		if found {
			idx++
		}
		start = 2 + idx
	}
	capHint := min(int(limit), max(total-start, 0)*160+128)
	out := c.replyBuf(capHint)
	bodyStart := len(out)
	dirPost := s.synthPostAttr(k)
	if dirPost == nil && snap.dirAttr.Type == fsTypeDir {
		da := s.remoteAttr(snap.dirAttr, dotFID)
		dirPost = &da
	}
	out = out.optPostAttr(dirPost).fixed(verf[:])

	pageEnd, eof, ok := readdirPageRange(len(snap.ents), func(i int) string { return snap.ents[i].name }, start, len(out)-bodyStart, int(limit), int(dircount), plus)
	if !ok {
		return nil, nfs3ErrTooSmall
	}

	parent := nfsKey{peer: k.peer, path: path.Dir(k.path)}
	if k.path == "/" {
		parent = nfsKey{path: "/"}
	}
	win := s.isWinPeer(k.peer)
	parentMK := normKey(parent, win)
	fidForLocked := func(mk nfsKey) uint64 {
		if n := s.byKey[mk]; n != nil {
			return n.fileID()
		}
		return nfsFileID(mk)
	}

	if !plus {
		type plainEnt struct {
			name   string
			fid    uint64
			cookie uint64
		}
		page := make([]plainEnt, pageEnd-start)
		s.mu.Lock()
		parentFID := fidForLocked(parentMK)
		for idx := range page {
			i := start + idx
			switch i {
			case 0:
				page[idx] = plainEnt{name: ".", fid: dotFID, cookie: 1}
			case 1:
				page[idx] = plainEnt{name: "..", fid: parentFID, cookie: 2}
			default:
				fe := snap.ents[i-2]
				mk := normKey(nfsKey{peer: k.peer, path: path.Join(k.path, fe.name)}, win)
				page[idx] = plainEnt{name: fe.name, fid: fidForLocked(mk), cookie: fe.cookie}
			}
		}
		s.mu.Unlock()
		for _, pe := range page {
			out = appendNFSDirEnt(out, s.boot, false, pe.fid, 0, pe.name, pe.cookie, nil)
		}
		return out.b(false).b(eof), nfs3OK
	}

	type pageEnt struct {
		name    string
		fid     uint64
		hid     uint64
		cookie  uint64
		fa      fsAttr
		hasAttr bool
	}
	page := make([]pageEnt, pageEnd-start)
	s.mu.Lock()
	dirNode := s.byID[id]
	if dirNode != nil {
		s.touchLocked(dirNode)
	}
	freshAttrs := s.mutGen == snap.fetchGen
	parentFID := fidForLocked(parentMK)
	for idx := range page {
		i := start + idx
		pe := &page[idx]
		switch i {
		case 0:
			pe.name, pe.fid, pe.cookie = ".", dotFID, 1
		case 1:
			pe.name, pe.fid, pe.cookie = "..", parentFID, 2
		default:
			fe := snap.ents[i-2]
			rk := nfsKey{peer: k.peer, path: path.Join(k.path, fe.name)}
			pe.name, pe.cookie = fe.name, fe.cookie
			if !freshAttrs {
				pe.fid = fidForLocked(normKey(rk, win))
				continue
			}
			cid := s.handleForLocked(rk, win)
			cn := s.byID[cid]
			if win && cn.key.path != rk.path {
				cn.key.path = rk.path
			}
			if fe.attr.Type != 0 {
				cn.fileType = fe.attr.Type
			}
			pe.fid = cn.fileID()
			pe.hid = cid
			pe.fa = fe.attr
			pe.hasAttr = true
		}
	}
	s.mu.Unlock()

	for idx := range page {
		pe := &page[idx]
		var attrPtr *nfsAttr
		if pe.hasAttr {
			a := s.remoteAttr(pe.fa, pe.fid)
			attrPtr = &a
		}
		out = appendNFSDirEnt(out, s.boot, true, pe.fid, pe.hid, pe.name, pe.cookie, attrPtr)
	}
	return out.b(false).b(eof), nfs3OK
}

func (s *nfsServer) nfsReaddir(ctx context.Context, c *nfsCall) (xdr, uint32) {
	return s.readdir(ctx, c, false)
}

func (s *nfsServer) nfsReaddirplus(ctx context.Context, c *nfsCall) (xdr, uint32) {
	return s.readdir(ctx, c, true)
}

func (s *nfsServer) nfsFsstat(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, _, _, st := s.fhArg(c)
	if st != nfs3OK {
		return nil, st
	}
	synth := fsStatFSReply{
		totalBytes: 1 << 40,
		freeBytes:  1 << 40,
		availBytes: 1 << 40,
		totalFiles: 1 << 24,
		freeFiles:  1 << 24,
	}
	r := synth
	switch nfsKindOf(k) {
	case nfsKindPeerRoot:
		got, err := s.ft.fsStatFS(ctx, k.peer, k.path)
		if err != nil {
			if s.ft.isPaused() || errors.Is(err, errPaused) {
				return nil, nfs3ErrJukebox
			}
		} else if got.totalBytes > 0 {
			r = got
		}
	case nfsKindRemote:
		got, err := s.ft.fsStatFS(ctx, k.peer, k.path)
		if err != nil {
			return nil, s.status(err)
		}
		if got.totalBytes > 0 {
			r = got
		}
	}
	return c.replyBuf(140).optPostAttr(s.synthPostAttr(k)).u64(r.totalBytes).u64(r.freeBytes).u64(r.availBytes).
		u64(r.totalFiles).u64(r.freeFiles).u64(r.freeFiles).u32(0), nfs3OK
}

func (s *nfsServer) nfsFsinfo(_ context.Context, c *nfsCall) (xdr, uint32) {
	k, _, _, st := s.fhArg(c)
	if st != nfs3OK {
		return nil, st
	}
	const props = 0x2 | 0x8 | 0x10
	return c.replyBuf(136).optPostAttr(s.synthPostAttr(k)).
		u32(maxFSIOLen).u32(maxFSIOLen).u32(4096).
		u32(maxFSIOLen).u32(maxFSIOLen).u32(4096).
		u32(64 << 10).u64(1 << 62).u32(0).u32(1).u32(props), nfs3OK
}

func (s *nfsServer) nfsPathconf(_ context.Context, c *nfsCall) (xdr, uint32) {
	k, _, _, st := s.fhArg(c)
	if st != nfs3OK {
		return nil, st
	}
	return c.replyBuf(112).optPostAttr(s.synthPostAttr(k)).u32(1).u32(255).b(true).b(true).b(false).b(true), nfs3OK
}

func (s *nfsServer) nfsCommit(ctx context.Context, c *nfsCall) (xdr, uint32) {
	k, _, _, st := s.fhArg(c)
	_ = c.d.u64()
	_ = c.d.u32()
	if st != nfs3OK {
		return nil, st
	}
	if c.d.err != nil {
		return nil, nfs3ErrInval
	}
	verf := s.boot
	if nfsKindOf(k) == nfsKindRemote {
		var err error
		if verf, err = s.ft.fsFsync(ctx, k.peer, k.path); err != nil {
			return nil, s.status(err)
		}
	}
	return c.replyBuf(124).wcc(s.synthPostAttr(k)).fixed(verf[:]), nfs3OK
}
