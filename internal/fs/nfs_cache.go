//go:build darwin && !ios

package fs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	nfsMaxHandles          = 65536
	nfsMaxHandleID         = uint64(1) << 62
	nfsMaxHandlesFileBytes = 4 << 20
	nfsHandlesFile         = "nfs-handles"
	nfsMaxCachedDirs       = 512
	nfsMaxCachedDirEntries = 262144
)

type lruElem[T any] struct {
	prev, next *lruElem[T]
	val        T
}

type lruList[T any] struct {
	head, tail *lruElem[T]
	n          int
}

func (l *lruList[T]) pushFront(v T) *lruElem[T] {
	e := &lruElem[T]{val: v, next: l.head}
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.n++
	return e
}

func (l *lruList[T]) remove(e *lruElem[T]) {
	if e == nil {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev, e.next = nil, nil
	l.n--
}

func (l *lruList[T]) moveToFront(e *lruElem[T]) {
	if e == nil || l.head == e {
		return
	}
	l.remove(e)
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.n++
}

func (l *lruList[T]) clear() {
	l.head, l.tail = nil, nil
	l.n = 0
}

type nfsKey struct {
	peer string
	path string
}

type nfsKind uint8

const (
	nfsKindRoot nfsKind = iota + 1
	nfsKindPeerRoot
	nfsKindNeverIndex
	nfsKindHome
	nfsKindRemote
)

func nfsKindOf(k nfsKey) nfsKind {
	switch {
	case k.peer == "" && k.path == "/":
		return nfsKindRoot
	case k.path == "/"+nfsNeverIndex:
		return nfsKindNeverIndex
	case k.peer != "" && k.path == "/~":
		return nfsKindHome
	case k.path == "/":
		return nfsKindPeerRoot
	default:
		return nfsKindRemote
	}
}

type nfsNode struct {
	elem     *lruElem[*nfsNode]
	pinned   bool
	key      nfsKey
	mapPath  string
	id       uint64
	fid      uint64
	fileType uint8
}

func (n *nfsNode) mapKey() nfsKey      { return nfsKey{peer: n.key.peer, path: n.mapPath} }
func (n *nfsNode) fileID() uint64      { return n.fid }
func (n *nfsNode) isKnownNonDir() bool { return n.fileType != 0 && n.fileType != fsTypeDir }

func nfsFileID(k nfsKey) uint64 {
	if k.peer == "" && (k.path == "" || k.path == "/") {
		return 1
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(k.peer))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(k.path))
	id := h.Sum64()
	if id <= 1 {
		id += 2
	}
	return id
}

func pathUnder(p, root string) bool {
	return root == "/" || p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

func rewriteRenamedWirePath(p, from, to, fallback string, win bool) string {
	if from == "/" {
		if p == "/" {
			return to
		}
		if strings.HasPrefix(p, "/") {
			return path.Join(to, strings.TrimPrefix(p, "/"))
		}
		return fallback
	}
	if !strings.HasPrefix(p, "/") || !strings.HasPrefix(from, "/") {
		return fallback
	}
	targetSlashes := strings.Count(from, "/") + 1
	cut := -1
	seen := 0
	for i := range len(p) {
		if p[i] == '/' {
			seen++
			if seen == targetSlashes {
				cut = i
				break
			}
		}
	}
	if cut < 0 {
		if seen == targetSlashes-1 {
			cut = len(p)
		} else {
			return fallback
		}
	}
	head := p[:cut]
	if head == from || (win && strings.EqualFold(head, from)) {
		if cut == len(p) {
			return to
		}
		return to + p[cut:]
	}
	return fallback
}

type nfsDirEnt struct {
	fsDirEntry
	cookie uint64
}

type nfsDirSnap struct {
	ents     []nfsDirEnt
	gen      uint64
	fetchGen uint64
	dirAttr  fsAttr
}

type nfsDirEntry struct {
	elem     *lruElem[*nfsDirEntry]
	id       uint64
	gen      uint64
	cookies  map[string]uint64
	nextCook uint64
	hasSnap  bool
	snap     nfsDirSnap
}

type dirFlight struct {
	done           chan struct{}
	snap           nfsDirSnap
	st             uint32
	leaderCanceled bool
}

type nfsDirCache struct {
	cur       map[uint64]*nfsDirEntry
	lru       lruList[*nfsDirEntry]
	totalEnts int
	nextGen   uint64
	flights   map[uint64]*dirFlight
}

func newNFSDirCache() nfsDirCache {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// Seed generation randomly in the lower 48 bits so clean restarts with
	// persisted handles cannot collide with prior cookie verifiers.
	seed := binary.BigEndian.Uint64(b[:]) & ((uint64(1) << 48) - 1)
	if seed == 0 {
		seed = 1
	}
	return nfsDirCache{
		cur:     map[uint64]*nfsDirEntry{},
		nextGen: seed,
		flights: map[uint64]*dirFlight{},
	}
}

func (dc *nfsDirCache) clear() {
	clear(dc.cur)
	dc.lru.clear()
	dc.totalEnts = 0
	clear(dc.flights)
}

func (dc *nfsDirCache) clearSnaps() {
	for _, e := range dc.cur {
		e.hasSnap = false
		e.snap = nfsDirSnap{}
	}
	dc.totalEnts = 0
	clear(dc.flights)
}

func (dc *nfsDirCache) invalidateSnap(id uint64) {
	if e, ok := dc.cur[id]; ok && e.hasSnap {
		dc.totalEnts -= len(e.snap.ents)
		e.hasSnap = false
		e.snap = nfsDirSnap{}
	}
	delete(dc.flights, id)
}

func (dc *nfsDirCache) dropCur(id uint64) {
	if e, ok := dc.cur[id]; ok {
		dc.lru.remove(e.elem)
		e.elem = nil
		if e.hasSnap {
			dc.totalEnts -= len(e.snap.ents)
		}
		delete(dc.cur, id)
	}
}

func (dc *nfsDirCache) drop(id uint64) {
	dc.dropCur(id)
	delete(dc.flights, id)
}

func (dc *nfsDirCache) validateCookie(id, cookie, reqGen uint64) (snap nfsDirSnap, hit, valid bool) {
	e := dc.cur[id]
	if e == nil || reqGen == 0 || reqGen != e.gen || cookie >= e.nextCook {
		return nfsDirSnap{}, false, false
	}
	dc.lru.moveToFront(e.elem)
	if e.hasSnap {
		return e.snap, true, true
	}
	return nfsDirSnap{}, false, true
}

func (dc *nfsDirCache) put(id uint64, list []fsDirEntry, fetchGen uint64, curDir fsAttr, cacheSnap bool) nfsDirSnap {
	e := dc.cur[id]
	if e == nil {
		for dc.lru.tail != nil && (len(dc.cur) >= nfsMaxCachedDirs || (cacheSnap && dc.totalEnts+len(list) > nfsMaxCachedDirEntries)) {
			dc.dropCur(dc.lru.tail.val.id)
		}
		dc.nextGen++
		e = &nfsDirEntry{
			id:       id,
			gen:      dc.nextGen,
			cookies:  make(map[string]uint64, len(list)),
			nextCook: 3,
		}
		e.elem = dc.lru.pushFront(e)
		dc.cur[id] = e
	} else {
		if e.hasSnap {
			dc.totalEnts -= len(e.snap.ents)
			e.hasSnap = false
			e.snap = nfsDirSnap{}
		}
		dc.lru.moveToFront(e.elem)
		if cacheSnap {
			for dc.lru.tail != nil && dc.lru.tail.val != e && dc.totalEnts+len(list) > nfsMaxCachedDirEntries {
				dc.dropCur(dc.lru.tail.val.id)
			}
		}
	}

	ents := make([]nfsDirEnt, len(list))
	var seen map[string]struct{}
	if cacheSnap {
		seen = make(map[string]struct{}, len(list))
	}
	for i, ent := range list {
		if seen != nil {
			seen[ent.name] = struct{}{}
		}
		ck := e.cookies[ent.name]
		if ck == 0 {
			ck = e.nextCook
			e.nextCook++
			e.cookies[ent.name] = ck
		}
		ents[i] = nfsDirEnt{fsDirEntry: ent, cookie: ck}
	}
	if seen != nil {
		for name := range e.cookies {
			if _, ok := seen[name]; !ok {
				delete(e.cookies, name)
			}
		}
	}
	slices.SortFunc(ents, func(a, b nfsDirEnt) int {
		return cmp.Compare(a.cookie, b.cookie)
	})
	snap := nfsDirSnap{
		ents:     ents,
		gen:      e.gen,
		fetchGen: fetchGen,
		dirAttr:  curDir,
	}
	if cacheSnap {
		e.snap = snap
		e.hasSnap = true
		dc.totalEnts += len(ents)
	}
	return snap
}

func (s *nfsServer) isWinPeer(peer string) bool {
	if peer == "" {
		return false
	}
	osName, ok := s.ft.b.PeerOS(peer)
	return ok && osName == "windows"
}

func normKey(k nfsKey, win bool) nfsKey {
	if win && k.peer != "" {
		k.path = strings.ToLower(k.path)
	}
	return k
}

func (s *nfsServer) touchLocked(n *nfsNode) {
	if !n.pinned {
		s.nodes.moveToFront(n.elem)
	}
}

func (s *nfsServer) node(fh []byte) (nfsKey, uint64, uint64, uint32) {
	if len(fh) != 16 {
		return nfsKey{}, 0, 0, nfs3ErrBadHandle
	}
	id := binary.BigEndian.Uint64(fh[8:])
	if id != 1 && [8]byte(fh[:8]) != s.boot {
		return nfsKey{}, 0, 0, nfs3ErrStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.byID[id]
	if n == nil {
		return nfsKey{}, 0, 0, nfs3ErrStale
	}
	s.touchLocked(n)
	return n.key, id, n.fileID(), nfs3OK
}

func (s *nfsServer) handleFor(k nfsKey) uint64 {
	win := s.isWinPeer(k.peer)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handleForLocked(k, win)
}

func (s *nfsServer) newNodeLocked(k, mk nfsKey, pinned bool) *nfsNode {
	n := &nfsNode{key: k, mapPath: mk.path, id: s.nextID, fid: nfsFileID(mk), pinned: pinned}
	s.nextID++
	s.byID[n.id] = n
	s.byKey[mk] = n
	if !pinned {
		n.elem = s.nodes.pushFront(n)
		for s.nodes.n > nfsMaxHandles {
			s.dropNode(s.nodes.tail.val)
		}
	}
	return n
}

func (s *nfsServer) handleForLocked(k nfsKey, win bool) uint64 {
	mk := normKey(k, win)
	if n := s.byKey[mk]; n != nil {
		s.touchLocked(n)
		return n.id
	}
	kind := nfsKindOf(k)
	pinned := kind == nfsKindRoot || kind == nfsKindPeerRoot
	return s.newNodeLocked(k, mk, pinned).id
}

func (s *nfsServer) recordFileType(id uint64, ft uint8) {
	if id == 0 || ft == 0 {
		return
	}
	s.mu.Lock()
	if n := s.byID[id]; n != nil {
		n.fileType = ft
	}
	s.mu.Unlock()
}

func (s *nfsServer) handleForAttr(k nfsKey, fa fsAttr) (id, fid uint64) {
	win := s.isWinPeer(k.peer)
	s.mu.Lock()
	id = s.handleForLocked(k, win)
	n := s.byID[id]
	if fa.Type != 0 {
		n.fileType = fa.Type
	}
	fid = n.fileID()
	s.mu.Unlock()
	return id, fid
}

func (s *nfsServer) dropNode(n *nfsNode) {
	if n == nil || n.pinned {
		return
	}
	if n.elem != nil {
		s.nodes.remove(n.elem)
		n.elem = nil
	}
	delete(s.byID, n.id)
	delete(s.byKey, n.mapKey())
	s.dc.drop(n.id)
}

func (s *nfsServer) collectSubtree(root nfsKey) []*nfsNode {
	var out []*nfsNode
	if root.peer == "" && root.path == "/" {
		for _, n := range s.byKey {
			out = append(out, n)
		}
		return out
	}
	for mk, n := range s.byKey {
		if mk.peer == root.peer && pathUnder(mk.path, root.path) {
			out = append(out, n)
		}
	}
	return out
}

func (s *nfsServer) forgetLocked(peer, p string, win bool) {
	root := normKey(nfsKey{peer: peer, path: path.Clean("/" + p)}, win)
	for _, n := range s.collectSubtree(root) {
		s.dropNode(n)
	}
}

func (s *nfsServer) renameKeys(peer, from, to string, win bool) {
	fromKey := nfsKey{peer: peer, path: from}
	toKey := nfsKey{peer: peer, path: to}
	fromMK := normKey(fromKey, win)
	toMK := normKey(toKey, win)
	fromNode := s.byKey[fromMK]
	fromIsNonDir := fromNode != nil && fromNode.isKnownNonDir()
	if fromMK == toMK {
		if fromIsNonDir {
			fromNode.key.path = to
			return
		}
		for _, n := range s.collectSubtree(fromMK) {
			n.key.path = rewriteRenamedWirePath(n.key.path, from, to, n.mapPath, win)
		}
		return
	}
	if fromIsNonDir {
		toNode := s.byKey[toMK]
		if toNode == nil || toNode.isKnownNonDir() {
			s.dropNode(toNode)
			delete(s.byKey, fromMK)
			fromNode.mapPath = toMK.path
			fromNode.key.path = to
			s.byKey[toMK] = fromNode
			return
		}
	}
	moved := s.collectSubtree(fromMK)
	for _, n := range s.collectSubtree(toMK) {
		if !pathUnder(n.mapKey().path, fromMK.path) {
			s.dropNode(n)
		}
	}
	for _, n := range moved {
		delete(s.byKey, n.mapKey())
	}
	for _, n := range moved {
		mk := n.mapKey()
		mk.path = toMK.path + strings.TrimPrefix(mk.path, fromMK.path)
		n.mapPath = mk.path
		n.key.path = rewriteRenamedWirePath(n.key.path, from, to, mk.path, win)
		s.byKey[mk] = n
	}
}

func (s *nfsServer) clearDirCache() {
	s.mu.Lock()
	if !s.closed {
		s.dc.clear()
		s.mutGen++
	}
	s.mu.Unlock()
}

func (s *nfsServer) invalidateDir(peerName, dir string) {
	win := s.isWinPeer(peerName)
	s.mu.Lock()
	if !s.closed {
		if dir == "" {
			s.dc.clearSnaps()
		} else {
			mk := normKey(nfsKey{peer: peerName, path: path.Clean("/" + dir)}, win)
			if n := s.byKey[mk]; n != nil {
				s.dc.invalidateSnap(n.id)
			}
		}
		s.mutGen++
	}
	s.mu.Unlock()
}

func (s *nfsServer) synthDir(k nfsKey) nfsAttr {
	return nfsAttr{ftype: nf3Dir, mode: 0o755, nlink: 2, uid: s.opUID, gid: s.opGID, size: 4096, used: 4096, fileid: nfsFileID(k), atime: s.started, mtime: s.started, ctime: s.started}
}

func (s *nfsServer) peerList() []string {
	if s.peers == nil {
		return nil
	}
	return s.peers()
}

func (s *nfsServer) rootDirState() (nfsAttr, []string, uint64) {
	peers := s.peerList()
	if !slices.IsSorted(peers) {
		peers = slices.Clone(peers)
		slices.Sort(peers)
	}
	s.mu.Lock()
	if !slices.Equal(peers, s.rootPeers) {
		s.rootPeers = slices.Clone(peers)
		s.rootGen++
		now := time.Now()
		mt := fsTime{sec: now.Unix(), nsec: uint32(now.Nanosecond())}
		if mt.sec < s.rootMtime.sec || (mt.sec == s.rootMtime.sec && mt.nsec <= s.rootMtime.nsec) {
			s.rootMtime.nsec++
			if s.rootMtime.nsec >= 1_000_000_000 {
				s.rootMtime.sec++
				s.rootMtime.nsec = 0
			}
		} else {
			s.rootMtime = mt
		}
	}
	mt := s.rootMtime
	gen := s.rootGen
	outPeers := s.rootPeers
	s.mu.Unlock()
	a := s.synthDir(nfsKey{path: "/"})
	a.atime, a.mtime, a.ctime = mt, mt, mt
	return a, outPeers, gen
}

func (s *nfsServer) remoteAttr(a fsAttr, fileid uint64) nfsAttr {
	na := nfsAttr{mode: a.mode, nlink: a.nlink, size: a.Size, used: a.used, fileid: fileid, atime: a.atime, mtime: a.mtime, ctime: a.ctime}
	switch a.Type {
	case fsTypeDir:
		na.ftype = nf3Dir
	case fsTypeLink:
		na.ftype = nf3Lnk
	default:
		na.ftype = nf3Reg
	}
	switch a.ownerClass & 3 {
	case fsOwnerSelf:
		na.uid, na.gid = s.opUID, s.opGID
	case fsOwnerRoot:
		na.uid, na.gid = 0, 0
	default:
		na.uid, na.gid = nfsNobody, nfsNobody
	}
	if a.ownerClass&fsOwnerInGroup != 0 {
		na.gid = s.opGID
	}
	return na
}

func (s *nfsServer) synthPostAttr(k nfsKey) *nfsAttr {
	switch nfsKindOf(k) {
	case nfsKindRoot:
		a, _, _ := s.rootDirState()
		return &a
	case nfsKindPeerRoot:
		a := s.synthDir(k)
		return &a
	case nfsKindNeverIndex:
		a := nfsAttr{ftype: nf3Reg, mode: 0o444, nlink: 1, uid: s.opUID, gid: s.opGID, fileid: nfsFileID(k), atime: s.started, mtime: s.started, ctime: s.started}
		return &a
	}
	return nil
}

func (s *nfsServer) homeTarget(ctx context.Context, peerName string) (string, uint32) {
	home, err := s.ft.peerHome(ctx, peerName)
	if err != nil {
		return "", s.status(err)
	}
	if home == "" {
		return "", nfs3ErrNoEnt
	}
	if home == "/" {
		return ".", nfs3OK
	}
	return strings.TrimPrefix(home, "/"), nfs3OK
}

func (s *nfsServer) homeAttr(k nfsKey, targetLen int) nfsAttr {
	return nfsAttr{
		ftype:  nf3Lnk,
		mode:   0o777,
		nlink:  1,
		uid:    s.opUID,
		gid:    s.opGID,
		size:   uint64(targetLen),
		fileid: nfsFileID(k),
		atime:  s.started,
		mtime:  s.started,
		ctime:  s.started,
	}
}

func (s *nfsServer) attrOfIDs(ctx context.Context, k nfsKey, id, fid uint64) (nfsAttr, uint32) {
	if nfsKindOf(k) == nfsKindHome {
		target, st := s.homeTarget(ctx, k.peer)
		if st != nfs3OK {
			return nfsAttr{}, st
		}
		return s.homeAttr(k, len(target)), nfs3OK
	}
	if a := s.synthPostAttr(k); a != nil {
		return *a, nfs3OK
	}
	a, err := s.ft.stat(ctx, k.peer, k.path)
	if err != nil {
		return nfsAttr{}, s.status(err)
	}
	s.recordFileType(id, a.Type)
	return s.remoteAttr(a, fid), nfs3OK
}

func (s *nfsServer) saveHandles() {
	if s.handlePath == "" {
		return
	}
	var (
		buf  bytes.Buffer
		line []byte
	)
	s.mu.Lock()
	fmt.Fprintf(&buf, "%s\t%d\n", hex.EncodeToString(s.boot[:]), s.nextID)
	appendNode := func(n *nfsNode) bool {
		line = line[:0]
		line = strconv.AppendUint(line, n.id, 10)
		line = append(line, '\t')
		line = strconv.AppendUint(line, n.fid, 10)
		line = append(line, '\t')
		line = strconv.AppendUint(line, uint64(n.fileType), 10)
		line = append(line, '\t')
		line = append(line, n.key.peer...)
		line = append(line, '\t')
		line = strconv.AppendQuote(line, n.key.path)
		if n.mapPath != n.key.path {
			line = append(line, '\t')
			line = strconv.AppendQuote(line, n.mapPath)
		}
		line = append(line, '\n')
		if buf.Len()+len(line) > nfsMaxHandlesFileBytes {
			return false
		}
		buf.Write(line)
		return true
	}
	var pinned []*nfsNode
	for _, n := range s.byID {
		if n.pinned && n.id != 1 {
			pinned = append(pinned, n)
		}
	}
	slices.SortFunc(pinned, func(a, b *nfsNode) int { return cmp.Compare(a.id, b.id) })
	ok := true
	for _, n := range pinned {
		if !appendNode(n) {
			ok = false
			break
		}
	}
	for e := s.nodes.head; ok && e != nil; e = e.next {
		if !appendNode(e.val) {
			ok = false
		}
	}
	s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.handlePath), 0o700); err != nil {
		s.ft.logf("yo: save nfs handles: %v", err)
		return
	}
	if err := sys.WriteFileAtomic(s.handlePath, buf.Bytes(), 0o600); err != nil {
		s.ft.logf("yo: save nfs handles: %v", err)
	}
}

func validPersistedNFSPath(p string) bool {
	return len(p) > 0 && len(p) <= maxFSPath && strings.HasPrefix(p, "/") &&
		!strings.ContainsRune(p, 0) && path.Clean(p) == p
}

func (s *nfsServer) loadHandles() {
	if s.handlePath == "" {
		return
	}
	f, err := os.Open(s.handlePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.ft.logf("yo: load nfs handles: %v", err)
		}
		return
	}
	data, rerr := io.ReadAll(io.LimitReader(f, nfsMaxHandlesFileBytes+1))
	_ = f.Close()
	// Consume-once checkpoint: remove before adopting s.boot so an unclean exit
	// rotates s.boot (ESTALE) instead of aliasing handles across files.
	if err := os.Remove(s.handlePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.ft.logf("yo: remove nfs handles: %v", err)
		return
	}
	if rerr != nil {
		s.ft.logf("yo: load nfs handles: %v", rerr)
		return
	}
	if !s.loadHandlesData(data) {
		s.ft.logf("yo: load nfs handles: ignored invalid checkpoint")
	}
}

func (s *nfsServer) loadHandlesData(data []byte) bool {
	if len(data) == 0 || len(data) > nfsMaxHandlesFileBytes {
		return false
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	hdr := strings.Split(strings.TrimSuffix(first, "\r"), "\t")
	if len(hdr) != 2 || len(hdr[0]) != 16 {
		return false
	}
	bootBytes, err := hex.DecodeString(hdr[0])
	if err != nil || len(bootBytes) != 8 {
		return false
	}
	nextID, err := strconv.ParseUint(hdr[1], 10, 64)
	if err != nil || nextID < 2 || nextID >= nfsMaxHandleID {
		return false
	}

	var (
		pinned  []*nfsNode
		regular []*nfsNode
		seenID         = map[uint64]struct{}{1: {}}
		seenKey        = map[nfsKey]struct{}{{path: "/"}: {}}
		maxID   uint64 = 1
	)
	for raw := range strings.SplitSeq(rest, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != 5 && len(cols) != 6 {
			continue
		}
		id, err1 := strconv.ParseUint(cols[0], 10, 64)
		fid, err2 := strconv.ParseUint(cols[1], 10, 64)
		ft, err3 := strconv.ParseUint(cols[2], 10, 8)
		p, err4 := strconv.Unquote(cols[4])
		mp := p
		var err5 error
		if len(cols) == 6 {
			mp, err5 = strconv.Unquote(cols[5])
		}
		peerName := cols[3]
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil ||
			id < 2 || id >= nfsMaxHandleID || fid <= 1 || uint8(ft) > fsTypeLink ||
			strings.ContainsAny(peerName, "/\x00") ||
			!validPersistedNFSPath(p) || !validPersistedNFSPath(mp) ||
			(mp != p && mp != strings.ToLower(p)) {
			continue
		}
		key := nfsKey{peer: peerName, path: p}
		kind := nfsKindOf(key)
		if kind == nfsKindRoot || (peerName == "" && kind != nfsKindNeverIndex) {
			continue
		}
		mk := nfsKey{peer: peerName, path: mp}
		if _, dup := seenID[id]; dup {
			continue
		}
		if _, dup := seenKey[mk]; dup {
			continue
		}
		isPinned := kind == nfsKindPeerRoot
		if !isPinned && len(regular) >= nfsMaxHandles {
			continue
		}
		seenID[id] = struct{}{}
		seenKey[mk] = struct{}{}
		if id > maxID {
			maxID = id
		}
		n := &nfsNode{
			pinned:   isPinned,
			key:      key,
			mapPath:  mp,
			id:       id,
			fid:      fid,
			fileType: uint8(ft),
		}
		if isPinned {
			pinned = append(pinned, n)
		} else {
			regular = append(regular, n)
		}
	}

	copy(s.boot[:], bootBytes)
	s.nextID = max(nextID, maxID+1)
	for _, n := range pinned {
		s.byID[n.id] = n
		s.byKey[n.mapKey()] = n
	}
	// Push in reverse so the first saved entry stays at nodes.head (MRU).
	for i := len(regular) - 1; i >= 0; i-- {
		n := regular[i]
		n.elem = s.nodes.pushFront(n)
		s.byID[n.id] = n
		s.byKey[n.mapKey()] = n
	}
	return true
}
